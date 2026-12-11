package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"sync"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/audit"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// Orchestrator drives service lifecycle: it translates configs, calls the
// Docker Engine API, and tracks convergence as Operations. Long-running
// convergence (readiness polling) happens in background goroutines.
type Orchestrator struct {
	cli          docker.Client
	store        *OperationStore
	log          *slog.Logger
	readyTimeout time.Duration
	mon          MonitorRegistrar    // optional P2 hook; nil disables
	monCfg       *MonitorConfigStore // optional monitoring persistence; nil disables
	audit        *audit.Store        // optional audit log; nil disables
	workerPort   string              // node-worker HTTP proxy port (default WorkerPort)
	grpcPort     string              // management gRPC port (default "9080"); leader write-forwarding targets it
	authToken    string              // bearer token forwarded to node-worker HTTP API (when auth enabled)

	// monApplied is the signature (see monitoringSignature) of the monitoring
	// block whose jobs this process last left running for a service — set by
	// every Register, including the startup rebuild. Update consults it to
	// re-register a block only when it actually changed: Register cancels and
	// restarts the jobs, and a restarted log check re-reads the whole log
	// (Tail: "all"), which would re-raise matches from history.
	monAppliedMu sync.Mutex
	monApplied   map[string]string
}

// MonitorRegistrar is the P2 monitoring hook implemented by monitor.Manager.
// It is a separate interface so orchestrator does not import the monitor
// package (no import cycle: monitor imports docker+config only). EmitEvent
// persists ad-hoc events (post-deploy smoke failures) into the durable queue.
type MonitorRegistrar interface {
	Register(service string, cfg *config.Monitoring)
	Unregister(service string)
	EmitEvent(service string, typ, level, msg, detail string)
}

// New constructs an Orchestrator over the given Docker client and operation
// store. readyTimeout bounds how long convergence is polled (default 5m).
func New(cli docker.Client, store *OperationStore, log *slog.Logger) *Orchestrator {
	if log == nil {
		log = slog.Default()
	}
	return &Orchestrator{
		cli:          cli,
		store:        store,
		log:          log,
		readyTimeout: 5 * time.Minute,
		monApplied:   map[string]string{},
	}
}

// AmILeader reports whether this daemon is the current swarm Raft leader
// (manager nodes only; worker nodes return false).
func (o *Orchestrator) AmILeader(ctx context.Context) (bool, error) {
	si, err := o.Self(ctx)
	if err != nil {
		return false, err
	}
	if !si.SwarmManager {
		return false, nil
	}
	return si.Leader, nil
}

// LeaderAddr returns the address of the current swarm leader (manager with
// ManagerStatus.Leader). Used by non-leader instances to proxy write ops.
func (o *Orchestrator) LeaderAddr(ctx context.Context) (string, error) {
	nodes, err := o.cli.ListNodes(ctx, nil)
	if err != nil {
		return "", err
	}
	for _, n := range nodes {
		if n.ManagerStatus != nil && n.ManagerStatus.Leader {
			return n.Status.Addr, nil
		}
	}
	return "", fmt.Errorf("no swarm leader found")
}

// SetReadyTimeout overrides the readiness polling deadline (e.g. for tests).
func (o *Orchestrator) SetReadyTimeout(d time.Duration) {
	if d > 0 {
		o.readyTimeout = d
	}
}

// SetWorkerPort overrides the port used when proxying to node workers
// (default WorkerPort). Pass the port this worker itself listens on —
// every worker in the cluster is expected to share the same port.
func (o *Orchestrator) SetWorkerPort(port string) {
	if port != "" {
		o.workerPort = port
	}
}

// nodePort returns the effective node-worker proxy port.
func (o *Orchestrator) nodePort() string {
	if o.workerPort != "" {
		return o.workerPort
	}
	return WorkerPort
}

// SetGRPCPort pins the management gRPC port. Non-leader managers forward
// writes to the leader's gRPC server on this port. Every worker in the cluster
// is expected to share the same port.
func (o *Orchestrator) SetGRPCPort(port string) {
	if port != "" {
		o.grpcPort = port
	}
}

// SetAuthToken configures the bearer token forwarded to node-worker HTTP APIs
// when auth is enabled (every worker shares the same token set). The manager
// uses this to authenticate the local-API proxy calls it makes to other nodes'
// /api/v1/local/* endpoints (processes, stats, exec, logs host, ...). Empty =
// no token sent (auth-disabled clusters).
func (o *Orchestrator) SetAuthToken(token string) {
	o.authToken = token
}

// grpcPortOf returns the effective management gRPC port.
func (o *Orchestrator) grpcPortOf() string {
	if o.grpcPort != "" {
		return o.grpcPort
	}
	return "9080"
}

// LeaderGRPCAddr resolves the swarm leader's management gRPC address
// (host:port). Used by the gRPC server to forward writes when this instance is
// not the leader.
func (o *Orchestrator) LeaderGRPCAddr(ctx context.Context) (string, error) {
	addr, err := o.LeaderAddr(ctx)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(addr, o.grpcPortOf()), nil
}

// SetMonitor wires the P2 monitoring registrar (nil disables).
func (o *Orchestrator) SetMonitor(m MonitorRegistrar) {
	o.mon = m
}

// SetMonitorConfigStore wires the monitoring persistence store (nil disables).
// Without it monitoring cannot be rebuilt after a Worker restart.
func (o *Orchestrator) SetMonitorConfigStore(s *MonitorConfigStore) {
	o.monCfg = s
}

// SetAudit wires the audit log (nil disables).
func (o *Orchestrator) SetAudit(a *audit.Store) {
	o.audit = a
}

// auditAction records a lifecycle action in the audit log.
func (o *Orchestrator) auditAction(ctx context.Context, action audit.Action, service string, ok bool, detail string) {
	if o.audit == nil {
		return
	}
	o.audit.Add(audit.Entry{
		Actor:   audit.ActorFromContext(ctx),
		Action:  action,
		Service: service,
		OK:      ok,
		Detail:  detail,
	})
}

// SelfInfo describes the local node and its swarm role. Used by the HTTP API
// and MCP to tell agents where this Worker sits in the cluster (HA awareness).
type SelfInfo struct {
	NodeID       string `json:"nodeId"`
	Hostname     string `json:"hostname"`
	Role         string `json:"role"`         // manager | worker
	Leader       bool   `json:"leader"`       // manager-only: swarm Raft leader
	State        string `json:"state"`        // node Status.State
	SwarmManager bool   `json:"swarmManager"` // this daemon runs swarm control plane
	Addr         string `json:"addr,omitempty"`
}

// Self returns the local node's identity and swarm role.
func (o *Orchestrator) Self(ctx context.Context) (SelfInfo, error) {
	info, err := o.cli.Info(ctx)
	if err != nil {
		return SelfInfo{}, err
	}
	si := SelfInfo{
		NodeID:       info.Swarm.NodeID,
		SwarmManager: info.Swarm.ControlAvailable,
	}
	if info.Swarm.NodeID != "" {
		node, err := o.cli.SelfNode(ctx)
		if err == nil {
			si.Hostname = node.Description.Hostname
			si.Role = node.Spec.Role
			si.State = node.Status.State
			si.Addr = node.Status.Addr
			if node.ManagerStatus != nil {
				si.Leader = node.ManagerStatus.Leader
			}
		}
	}
	return si, nil
}

// IsSwarmManager reports whether the local daemon participates in the swarm
// control plane (a manager), regardless of leadership. Used by the gRPC layer
// to decide whether a write RPC can be executed locally when leader forwarding
// is impossible (e.g. an unspecified leader advertise addr).
func (o *Orchestrator) IsSwarmManager(ctx context.Context) bool {
	info, err := o.cli.Info(ctx)
	return err == nil && info.Swarm.ControlAvailable
}

// ensureSwarmManager guards swarm control-plane operations: only a daemon with
// ControlAvailable (a manager) can create/update/scale services. Worker nodes
// return a clear error instead of the engine's cryptic one.
func (o *Orchestrator) ensureSwarmManager(ctx context.Context) error {
	info, err := o.cli.Info(ctx)
	if err != nil {
		return fmt.Errorf("engine info: %w", err)
	}
	if !info.Swarm.ControlAvailable {
		return fmt.Errorf("this node is not a swarm manager (state %q); control-plane operations require a manager", info.Swarm.LocalNodeState)
	}
	return nil
}

// Deploy translates a config into a service spec, pulls the image if needed,
// creates the service, and starts background readiness polling. Returns a
// pending Operation.
func (o *Orchestrator) Deploy(ctx context.Context, cfg *config.Config) (*Operation, error) {
	if err := o.ensureSwarmManager(ctx); err != nil {
		return nil, err
	}
	spec, err := Translate(cfg)
	if err != nil {
		return nil, fmt.Errorf("translate: %w", err)
	}
	auth, err := o.resolveRegistryAuth(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("registry auth: %w", err)
	}
	if err := o.pullIfNeeded(ctx, cfg, auth); err != nil {
		return nil, fmt.Errorf("image pull: %w", err)
	}
	id, err := o.cli.ServiceCreate(ctx, spec, auth)
	if err != nil {
		return nil, fmt.Errorf("service create: %w", err)
	}
	op := newOperation(OpCreate, cfg.Service.Name)
	op.ServiceID = id
	op.Replicas = replicasOf(cfg)
	op.Mode = cfg.Service.Mode
	op.AppendStep(fmt.Sprintf("service created (id=%s, replicas=%d)", id, op.Replicas))
	o.store.Put(op)
	go func() {
		// Precheck before readiness: warn early on the empty-resolv.conf trap.
		o.resolvPrecheckOp(context.Background(), op, cfg)
		o.pollReadiness(op, id, configHasHealth(cfg))
		o.runPostDeployChecks(op, cfg)
	}()
	o.registerMonitor(cfg)
	o.saveMonitoring(cfg.Service.Name, cfg.Monitoring)
	o.auditAction(ctx, audit.ActionDeploy, cfg.Service.Name, true, "service="+cfg.Service.Image)
	return op, nil
}

// Update applies a new config to a service. Three-phase by design:
//
//  1. no-op guard — when the incoming config is config-equivalent to the LIVE
//     spec (not to some stale text snapshot) and does not mention monitoring,
//     the update is skipped entirely. A page "save without changes" must never
//     roll a service, and must never resurrect an outdated snapshot over a
//     newer live state.
//  2. pre-pull (image changed only) — every node currently running the
//     service pulls the new image through the registry relay BEFORE the
//     cutover. Any node failing aborts the switch (fail closed): a
//     half-pulled fleet must not roll, and for opsguard_worker — the relay
//     itself — pull-at-cutover would depend on the very task being replaced.
//  3. cutover + readiness polling — the ordinary full-spec update.
//
// Monitoring is applied by the "mentioned" rule (see
// config.MonitoringMentioned) whenever the no-op guard does not return: a
// config that states a monitoring block persists it and — only when that
// block differs from the one whose jobs are already running — re-registers
// it; a config that does not leaves the running jobs and the persisted block
// untouched.
//
// A service block that is equivalent to the live spec never reaches the
// engine, even when monitoring is mentioned (alert-rule apply/disable, an edit
// that only touches the monitoring block): phases 2/3 are skipped too.
// Reverse-translate is lossless only for fields the contract models, which is
// acceptable exactly because an equivalent config is never written back.
//
// Phases 2/3 run in the background; the returned Operation tracks them.
func (o *Orchestrator) Update(ctx context.Context, name string, cfg *config.Config) (*Operation, error) {
	if err := o.ensureSwarmManager(ctx); err != nil {
		return nil, err
	}
	spec, err := Translate(cfg)
	if err != nil {
		return nil, fmt.Errorf("translate: %w", err)
	}
	auth, err := o.resolveRegistryAuth(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("registry auth: %w", err)
	}
	live, err := o.cli.GetService(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("service %q: %w", name, err)
	}

	serviceUnchanged := o.serviceEquivalentToLive(ctx, live, spec)
	// A mentioned block that is already what this process runs needs no
	// Register: Register cancels and restarts the jobs, and a restarted log
	// check re-reads the whole log (Tail: "all") and re-raises old matches.
	// Page edits carry the monitoring block once the prefill shows it, so an
	// unchanged block must not turn every save into a probe restart.
	monitoringChanged := cfg.MonitoringMentioned() && !o.monitoringRunning(name, cfg.Monitoring)

	// No-op guard: service block equivalent to the live spec AND nothing to
	// apply on the monitoring side → skip without writing. (A monitoring block
	// that states something new is never swallowed here: the alert-rule
	// cascade relies on Update applying and persisting it, see the
	// monitoring-only exit below.)
	if serviceUnchanged && !monitoringChanged {
		op := newOperation(OpUpdate, name)
		op.ServiceID = live.ID
		op.Replicas = replicasOf(cfg)
		op.Mode = cfg.Service.Mode
		op.AppendStep("config is equivalent to the live spec; nothing to update")
		op.SetStatus(OpStatusDone, "")
		o.store.Put(op)
		o.auditAction(ctx, audit.ActionUpdate, name, true, "no-op (config-equivalent to live spec)")
		return op, nil
	}

	op := newOperation(OpUpdate, name)
	op.ServiceID = live.ID
	op.Replicas = replicasOf(cfg)
	op.Mode = cfg.Service.Mode
	o.store.Put(op)
	// Monitoring follows the submitted config immediately (not after the
	// background cutover): the alert-rule cascade disable path depends on the
	// jobs being stopped once Update returns, without polling the operation.
	// A config that does not mention monitoring leaves both the running jobs
	// and the persisted block alone: the engine carries no monitoring, and
	// registering what is not stated would stop probes registered elsewhere
	// until the next restart rebuilt them from the untouched persisted block.
	if monitoringChanged {
		o.registerMonitor(cfg)
	}
	if cfg.MonitoringMentioned() {
		// Also for an unchanged block: persistence is idempotent and this
		// recovers a block whose earlier write failed.
		o.saveMonitoring(name, cfg.Monitoring)
	}
	if serviceUnchanged {
		// Monitoring-only update: the engine spec is left exactly as it is.
		op.AppendStep("service config is equivalent to the live spec; engine spec left untouched, monitoring applied")
		o.finishMonitoringOnly(op, cfg)
		o.auditAction(ctx, audit.ActionUpdate, name, true, "monitoring only (service config equivalent to live spec)")
		return op, nil
	}
	o.auditAction(ctx, audit.ActionUpdate, name, true, "submitted; image="+cfg.Service.Image)
	go o.executeUpdate(op, live, spec, cfg, auth)
	return op, nil
}

// serviceEquivalentToLive reports whether spec means the same as the live
// service's spec. ReverseTranslate failure (e.g. an unmodelable spec) counts
// as changed, so the ordinary update runs rather than silently ignoring real
// changes. Both specs are normalized first: engine-stored specs carry
// semantically-empty wrappers (empty DNSConfig{}, empty Privileges) that would
// otherwise turn every save into a spurious roll.
func (o *Orchestrator) serviceEquivalentToLive(ctx context.Context, live docker.Service, spec docker.ServiceSpec) bool {
	cfgLive, err := ReverseTranslateResolved(ctx, o.cli, live)
	if err != nil {
		return false
	}
	specLive, err := Translate(cfgLive)
	if err != nil {
		return false
	}
	return reflect.DeepEqual(normalizeSpec(specLive), normalizeSpec(spec))
}

// finishMonitoringOnly completes a monitoring-only update. The block's
// post-deploy smoke checks still run once, as they do after an ordinary
// update, so adding one to an otherwise unchanged service is testable.
func (o *Orchestrator) finishMonitoringOnly(op *Operation, cfg *config.Config) {
	if len(cfg.Monitoring.PostDeployChecks) == 0 || o.mon == nil {
		op.SetStatus(OpStatusDone, "")
		return
	}
	go func() {
		o.runPostDeployChecks(op, cfg)
		op.SetStatus(OpStatusDone, "")
	}()
}

// executeUpdate is Update's background phase: manager-local pull (private
// registries), fleet-wide pre-pull on image change, cutover, readiness poll.
func (o *Orchestrator) executeUpdate(op *Operation, live docker.Service, spec docker.ServiceSpec, cfg *config.Config, auth string) {
	ctx := context.Background()
	name := live.Spec.Name

	// Manager-local pull when auth is configured or policy demands it — same
	// semantics as the old synchronous path, now surfaced as an op failure
	// instead of an RPC error.
	if err := o.pullIfNeeded(ctx, cfg, auth); err != nil {
		op.AppendStep("image pull: " + err.Error())
		op.SetStatus(OpStatusFailed, "image pull failed; service untouched")
		return
	}

	// Pre-pull the new image wherever the service runs before switching.
	newImage := cfg.Service.Image
	oldImage := live.Spec.TaskTemplate.ContainerSpec.Image
	if newImage != "" && oldImage != newImage {
		nodes, err := o.cli.ListNodes(ctx, nil)
		if err != nil {
			op.AppendStep("pre-pull skipped (list nodes): " + err.Error())
		} else {
			hostnames := map[string]string{}
			addrs := map[string]string{}
			for _, n := range nodes {
				hn := n.Description.Hostname
				if hn == "" {
					hn = n.ID
				}
				hostnames[n.ID] = hn
				if n.Status.State == "ready" && n.Status.Addr != "" {
					addrs[n.ID] = n.Status.Addr
				}
			}
			selfID, err := o.SelfNodeID(ctx)
			if err != nil {
				op.AppendStep("pre-pull skipped (self node): " + err.Error())
			} else if targets, _ := o.runningNodesOf(ctx, name); len(targets) > 0 {
				op.AppendStep(fmt.Sprintf("image %s → %s: pre-pulling on %d node(s)", oldImage, newImage, len(targets)))
				if failed := o.runPullFanout(op, newImage, targets, addrs, hostnames, selfID); failed > 0 {
					op.SetStatus(OpStatusFailed, fmt.Sprintf("pre-pull failed on %d/%d node(s); update aborted, service untouched", failed, len(targets)))
					return
				}
			}
		}
	}

	if err := o.cli.ServiceUpdate(ctx, name, spec, auth); err != nil {
		op.AppendStep("service update: " + err.Error())
		op.SetStatus(OpStatusFailed, fmt.Sprintf("service update: %v", err))
		return
	}
	op.AppendStep(fmt.Sprintf("service updated (id=%s)", live.ID))
	o.resolvPrecheckOp(ctx, op, cfg)
	o.pollReadiness(op, live.ID, configHasHealth(cfg))
	o.runPostDeployChecks(op, cfg)
}

// Scale adjusts the replica count and polls convergence.
func (o *Orchestrator) Scale(ctx context.Context, name string, replicas uint64) (*Operation, error) {
	if err := o.ensureSwarmManager(ctx); err != nil {
		return nil, err
	}
	if err := o.cli.ServiceScale(ctx, name, replicas); err != nil {
		return nil, fmt.Errorf("service scale: %w", err)
	}
	svc, err := o.cli.GetService(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("service inspect after scale: %w", err)
	}
	op := newOperation(OpScale, name)
	op.ServiceID = svc.ID
	op.Replicas = replicas
	op.Mode = modeString(svc.Spec.Mode)
	op.AppendStep(fmt.Sprintf("scaled to %d replicas", replicas))
	o.store.Put(op)
	go o.pollReadiness(op, svc.ID, serviceHasHealth(svc))
	o.auditAction(ctx, audit.ActionScale, name, true, fmt.Sprintf("replicas=%d", replicas))
	return op, nil
}

// Restart forces swarm to re-create the service's tasks (docker service
// update --force equivalent) and polls convergence.
func (o *Orchestrator) Restart(ctx context.Context, name string) (*Operation, error) {
	if err := o.ensureSwarmManager(ctx); err != nil {
		return nil, err
	}
	if err := o.cli.ServiceRestart(ctx, name); err != nil {
		return nil, fmt.Errorf("service restart: %w", err)
	}
	svc, err := o.cli.GetService(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("service inspect after restart: %w", err)
	}
	op := newOperation(OpRestart, name)
	op.ServiceID = svc.ID
	op.AppendStep(fmt.Sprintf("force-updated (id=%s)", svc.ID))
	o.store.Put(op)
	go o.pollReadiness(op, svc.ID, serviceHasHealth(svc))
	o.auditAction(ctx, audit.ActionRestart, name, true, "force")
	return op, nil
}

// Remove deletes a service. Returns a done Operation (no convergence to poll).
func (o *Orchestrator) Remove(ctx context.Context, name string) (*Operation, error) {
	if err := o.ensureSwarmManager(ctx); err != nil {
		return nil, err
	}
	if err := o.cli.ServiceRemove(ctx, name); err != nil {
		return nil, fmt.Errorf("service remove: %w", err)
	}
	op := newOperation(OpRemove, name)
	op.AppendStep("service removed")
	op.SetStatus(OpStatusDone, "")
	o.store.Put(op)
	if o.mon != nil {
		o.mon.Unregister(name)
	}
	o.forgetMonitoring(name)
	if o.monCfg != nil {
		if err := o.monCfg.Delete(name); err != nil {
			o.log.Error("remove persisted monitoring config", "service", name, "err", err)
		}
	}
	o.auditAction(ctx, audit.ActionRemove, name, true, "removed")
	return op, nil
}

// ListServices returns services, optionally filtered by label.
func (o *Orchestrator) ListServices(ctx context.Context, label string) ([]docker.Service, error) {
	f := docker.Filter{}
	if label != "" {
		f["label"] = []string{label}
	}
	return o.cli.ListServices(ctx, f)
}

// ServiceDetail is the GET /services/{name} response: service + tasks + health.
type ServiceDetail struct {
	Service docker.Service `json:"service"`
	Tasks   []docker.Task  `json:"tasks"`
	Running int            `json:"running"`
	Desired int            `json:"desired"`
	Healthy int            `json:"healthy"`
}

// Inspect returns a service detail with task counts and health.
func (o *Orchestrator) Inspect(ctx context.Context, name string) (ServiceDetail, error) {
	svc, err := o.cli.GetService(ctx, name)
	if err != nil {
		return ServiceDetail{}, err
	}
	tasks, err := o.cli.ServiceTasks(ctx, svc.ID)
	if err != nil {
		return ServiceDetail{}, err
	}
	d := ServiceDetail{Service: svc, Tasks: tasks}
	hasHealth := serviceHasHealth(svc)
	var candidates []docker.Task
	for _, t := range tasks {
		if t.DesiredState == "running" {
			d.Desired++
			if t.Status.State == "running" {
				d.Running++
				if !hasHealth {
					d.Healthy++
				} else if t.Status.ContainerStatus.ContainerID != "" {
					candidates = append(candidates, t)
				}
			}
		}
	}
	d.Healthy += o.countHealthy(ctx, candidates)
	return d, nil
}

// GetOperation returns an operation snapshot.
func (o *Orchestrator) GetOperation(id string) (Operation, bool) {
	return o.store.Get(id)
}

// ---- readiness polling ----

type readyState struct {
	running, desired, healthy int
	taskErrors                []string
}

func (o *Orchestrator) computeReady(ctx context.Context, serviceID string, hasHealth bool) (readyState, error) {
	tasks, err := o.cli.ServiceTasks(ctx, serviceID)
	if err != nil {
		return readyState{}, err
	}
	rs := readyState{}
	var candidates []docker.Task
	for _, t := range tasks {
		if t.DesiredState == "running" {
			rs.desired++
			if t.Status.State == "running" {
				rs.running++
				if hasHealth {
					if t.Status.ContainerStatus.ContainerID != "" {
						candidates = append(candidates, t)
					}
				} else {
					rs.healthy++
				}
			}
		}
		if t.Status.Err != "" {
			rs.taskErrors = append(rs.taskErrors, fmt.Sprintf("task %s state=%s err=%s", t.ID, t.Status.State, t.Status.Err))
		}
	}
	rs.healthy += o.countHealthy(ctx, candidates)
	return rs, nil
}

// pollReadiness polls the service until all replicas are running (and healthy
// if a healthcheck is configured), the deadline expires, or the context is
// cancelled. It mutates op's status/steps.
func (o *Orchestrator) pollReadiness(op *Operation, serviceID string, hasHealth bool) {
	ctx, cancel := context.WithTimeout(context.Background(), o.readyTimeout)
	defer cancel()

	backoff := time.Second
	for {
		rs, err := o.computeReady(ctx, serviceID, hasHealth)
		if err != nil {
			op.AppendStep(fmt.Sprintf("readiness check error: %v", err))
		} else {
			op.AppendStep(fmt.Sprintf("running=%d desired=%d healthy=%d", rs.running, rs.desired, rs.healthy))
			for _, e := range rs.taskErrors {
				op.AppendStep(e)
			}
			if rs.desired > 0 && rs.running == rs.desired && rs.healthy == rs.running {
				op.SetStatus(OpStatusHealthy, "")
				return
			}
		}

		select {
		case <-ctx.Done():
			if rs.running > 0 {
				op.SetStatus(OpStatusPartial, fmt.Sprintf("convergence timeout: %d/%d running", rs.running, rs.desired))
			} else {
				op.SetStatus(OpStatusFailed, "convergence timeout: no replicas running")
			}
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff = backoff * 3 / 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

// Engine exposes the underlying docker client (for the gRPC layer's resolved
// reverse-translate; do not use it to bypass the orchestrator).
func (o *Orchestrator) Engine() docker.Client { return o.cli }

// normalizeSpec nils out semantically-empty engine wrappers so the no-op
// guard compares meaning, not JSON shape: an engine-stored spec may carry
// `DNSConfig: {}` or `Privileges: {null,null,false}` (stack-deploy leftovers)
// that a config-translated spec legitimately omits.
func normalizeSpec(s docker.ServiceSpec) docker.ServiceSpec {
	if dc := s.TaskTemplate.ContainerSpec.DNSConfig; dc != nil &&
		len(dc.Nameservers) == 0 && len(dc.Search) == 0 && len(dc.Options) == 0 {
		s.TaskTemplate.ContainerSpec.DNSConfig = nil
	}
	if p := s.TaskTemplate.ContainerSpec.Privileges; p != nil &&
		len(p.SecurityOpt) == 0 && p.Capabilities == nil {
		s.TaskTemplate.ContainerSpec.Privileges = nil
	}
	return s
}

// ---- helpers ----

func replicasOf(cfg *config.Config) uint64 {
	if cfg.Service.Replicas != nil {
		return *cfg.Service.Replicas
	}
	return 1
}

// resolveRegistryAuth computes the X-Registry-Auth header value (base64 of a
// ~/.docker/config.json) from the config. Inline takes precedence; otherwise a
// swarm secret's Data (itself base64) is decoded and re-encoded.
func (o *Orchestrator) resolveRegistryAuth(ctx context.Context, cfg *config.Config) (string, error) {
	ra := cfg.Service.RegistryAuth
	if ra == nil {
		return "", nil
	}
	if ra.Inline != "" {
		return ra.Inline, nil
	}
	if ra.SecretRef != "" {
		sec, err := o.cli.GetSecret(ctx, ra.SecretRef)
		if err != nil {
			return "", fmt.Errorf("secret %q: %w", ra.SecretRef, err)
		}
		data, err := base64.StdEncoding.DecodeString(sec.Spec.Data)
		if err != nil {
			return "", fmt.Errorf("secret %q is not valid base64: %w", ra.SecretRef, err)
		}
		return base64.StdEncoding.EncodeToString(data), nil
	}
	return "", nil
}

// pullIfNeeded pulls the image explicitly when the policy is "always" or when
// private registry auth is configured (so the manager has the image before
// tasks start; also surfaces pull errors synchronously).
func (o *Orchestrator) pullIfNeeded(ctx context.Context, cfg *config.Config, auth string) error {
	if cfg.Service.ImagePullPolicy != "always" && auth == "" {
		return nil
	}
	o.log.Info("pulling image", "image", cfg.Service.Image)
	return o.cli.ImagePull(ctx, cfg.Service.Image, auth)
}

// registerMonitor wires the config's monitoring block into the P2 monitor
// and records it as the block whose jobs are now running.
func (o *Orchestrator) registerMonitor(cfg *config.Config) {
	if o.mon != nil {
		o.mon.Register(cfg.Service.Name, &cfg.Monitoring)
		o.markMonitoringApplied(cfg.Service.Name, cfg.Monitoring)
	}
}

// monitoringSignature identifies a monitoring block by the jobs it runs. JSON
// with the block's omitempty tags folds nil and empty lists together, so a
// block read back from the persistence file compares equal to a freshly
// parsed one. Empty when the block cannot be encoded (never matches).
func monitoringSignature(m config.Monitoring) string {
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(b)
}

// monitoringRunning reports whether this process already runs exactly that
// block's jobs for the service. A disabled block counts as running: nothing is
// supposed to run for it. Unknown (never registered in this process, or no
// monitor wired) reads as not running, so the caller registers.
func (o *Orchestrator) monitoringRunning(service string, m config.Monitoring) bool {
	sig := monitoringSignature(m)
	if sig == "" {
		return false
	}
	o.monAppliedMu.Lock()
	defer o.monAppliedMu.Unlock()
	return o.monApplied[service] == sig
}

// markMonitoringApplied records the block whose jobs this process just left
// running for the service (see Orchestrator.monApplied).
func (o *Orchestrator) markMonitoringApplied(service string, m config.Monitoring) {
	sig := monitoringSignature(m)
	o.monAppliedMu.Lock()
	defer o.monAppliedMu.Unlock()
	if o.monApplied == nil {
		o.monApplied = map[string]string{}
	}
	o.monApplied[service] = sig
}

// forgetMonitoring drops the recorded block for a removed service.
func (o *Orchestrator) forgetMonitoring(service string) {
	o.monAppliedMu.Lock()
	defer o.monAppliedMu.Unlock()
	delete(o.monApplied, service)
}

// saveMonitoring persists the monitoring block alongside registerMonitor so a
// restart can rebuild the jobs. Failure only logs: monitoring runs until the
// next restart, and the next Deploy/Update retries persistence.
func (o *Orchestrator) saveMonitoring(service string, m config.Monitoring) {
	if o.monCfg == nil {
		return
	}
	if err := o.monCfg.Put(service, m); err != nil {
		o.log.Error("persist monitoring config", "service", service, "err", err)
	}
}

// RestoreMonitors rebuilds monitor jobs at startup from the persisted configs:
// for every service whose monitoring was persisted AND that still exists in
// the swarm, register it again (disabled blocks are skipped — nothing to run).
// Entries whose service no longer exists are pruned (removed outside OpsGuard).
// Returns the number of jobs restored and entries pruned.
func (o *Orchestrator) RestoreMonitors(ctx context.Context) (restored, pruned int, err error) {
	if o.monCfg == nil {
		return 0, 0, nil
	}
	configs, err := o.monCfg.All()
	if err != nil {
		return 0, 0, err
	}
	if len(configs) == 0 {
		return 0, 0, nil
	}
	services, err := o.cli.ListServices(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("list services: %w", err)
	}
	alive := make(map[string]struct{}, len(services))
	for _, svc := range services {
		alive[svc.Spec.Name] = struct{}{}
	}
	for name, m := range configs {
		if _, ok := alive[name]; !ok {
			if derr := o.monCfg.Delete(name); derr != nil {
				o.log.Error("prune stale monitoring config", "service", name, "err", derr)
				continue
			}
			pruned++
			continue
		}
		if o.mon == nil {
			continue
		}
		// A disabled block is recorded as applied too: nothing should run for
		// it, so a later Update carrying the same block is not a change.
		o.markMonitoringApplied(name, m)
		if !m.Enabled {
			continue
		}
		mm := m
		o.mon.Register(name, &mm)
		restored++
	}
	return restored, pruned, nil
}

func configHasHealth(cfg *config.Config) bool {
	hc := cfg.Service.Healthcheck
	return hc != nil && len(hc.Test) > 0
}

func serviceHasHealth(svc docker.Service) bool {
	hc := svc.Spec.TaskTemplate.ContainerSpec.Healthcheck
	return hc != nil && len(hc.Test) > 0
}

// healthyNodeTimeout bounds one node worker's batch health lookup during
// cross-node aggregation (aligned with StreamNodeStats' per-node timeout): a
// slow or unreachable node must not stall the others or the caller.
const healthyNodeTimeout = 5 * time.Second

// countHealthy counts healthy containers among the given tasks: local tasks
// go through the local engine, remote tasks are grouped by node and queried
// in one batch request per node worker (fan-out with a per-node timeout).
// tasks must be pre-filtered to DesiredState=running && Status.State=running
// && ContainerID != "". Unreachable nodes, timeouts, and node workers without
// the health endpoint all count their tasks as not healthy (the pre-existing
// behavior); this function never returns an error.
func (o *Orchestrator) countHealthy(ctx context.Context, tasks []docker.Task) int {
	if len(tasks) == 0 {
		return 0
	}
	// Fall back to all-local when the self node can't be identified (matches
	// the old single-engine behavior, which is the whole path on single-node
	// swarms anyway).
	selfID, err := o.SelfNodeID(ctx)
	if err != nil {
		o.log.Warn("countHealthy: self node unknown, inspecting all tasks locally", "err", err)
	}
	var local []docker.Task
	remote := map[string][]string{} // nodeID -> container IDs
	for _, t := range tasks {
		cid := t.Status.ContainerStatus.ContainerID
		if err != nil || t.NodeID == "" || t.NodeID == selfID {
			local = append(local, t)
		} else {
			remote[t.NodeID] = append(remote[t.NodeID], cid)
		}
	}

	healthy := 0
	for _, t := range local {
		cid := t.Status.ContainerStatus.ContainerID
		if ci, err := o.cli.ContainerInspect(ctx, cid); err == nil && ci.State.Health != nil && ci.State.Health.Status == "healthy" {
			healthy++
		}
	}
	if len(remote) == 0 {
		return healthy
	}

	addrs, err := o.nodeAddrs(ctx)
	if err != nil {
		o.log.Warn("countHealthy: node addresses unavailable, remote tasks count as not healthy", "err", err)
		return healthy
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for nodeID, cids := range remote {
		addr, ok := addrs[nodeID]
		if !ok {
			o.log.Warn("countHealthy: no address for node, its tasks count as not healthy", "node", nodeID, "containers", len(cids))
			continue
		}
		wg.Add(1)
		go func(nodeID, addr string, cids []string) {
			defer wg.Done()
			nctx, cancel := context.WithTimeout(ctx, healthyNodeTimeout)
			defer cancel()
			health, err := o.NodeClientByAddr(addr).ContainerHealth(nctx, cids)
			if err != nil {
				o.log.Warn("countHealthy: node health lookup failed, its tasks count as not healthy", "node", nodeID, "addr", addr, "err", err)
				return
			}
			n := 0
			for _, cid := range cids {
				if health[cid] == "healthy" {
					n++
				}
			}
			mu.Lock()
			healthy += n
			mu.Unlock()
		}(nodeID, addr, cids)
	}
	wg.Wait()
	return healthy
}

// modeString reduces a ServiceMode struct to "replicated" | "global" | "".
func modeString(m docker.ServiceMode) string {
	switch {
	case m.Replicated != nil:
		return "replicated"
	case m.Global != nil:
		return "global"
	}
	return ""
}

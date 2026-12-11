// Package grpcapi implements the Worker side of the OpsGuard management gRPC
// service (proto/opsguard.proto). It is a thin adapter over the existing
// orchestrator / monitor / audit / nodeagent logic — the HTTP management API
// and this gRPC service expose the same capabilities, just over different
// transports. The node-level local API (nodeagent stats/exec/host) stays on
// HTTP and is reached via the orchestrator's NodeClient.
package grpcapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/audit"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/grpcapi/pb"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/monitor"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/nodeagent"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/orchestrator"

	"gopkg.in/yaml.v3"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Server implements pb.ManagementServiceServer. It holds the backends; each
// handler delegates to the orchestrator/monitor/audit/nodeagent layers exactly
// as the HTTP API did.
type Server struct {
	pb.UnimplementedManagementServiceServer

	orch   *orchestrator.Orchestrator
	events *monitor.EventStore
	audit  *audit.Store
	local  *nodeagent.API
	log    *slog.Logger

	// tunnel owns the reverse IdP HTTP tunnel (server-initiated bidi stream);
	// the local /idp-proxy/ HTTP handler forwards in-cluster IdP requests
	// through it. nil when the Worker has no tunnel (older servers / node role).
	tunnel *TunnelManager

	// leader forwarding: an internal gRPC client to the swarm leader's
	// management service, used by non-leader managers for write RPCs. Cached
	// per leader address; rebuilt when leadership changes.
	leaderMu    sync.Mutex
	leaderAddr  string // cached leader host:port
	leaderConn  *grpc.ClientConn
	leaderToken string // token forwarded from the incoming request's metadata

	// stop is closed by Shutdown. Long-lived streams (event/audit
	// subscriptions, log follows) derive their context from it through
	// streamCtx, so they return when this process is told to stop instead of
	// only when the client goes away.
	stopOnce sync.Once
	stopMu   sync.Mutex
	stop     chan struct{}
}

// New creates a management gRPC server. All backends are required for a
// manager-role worker. local is the nodeagent.API used for NodeStats and
// StreamLogs on this node. tunnel is the reverse IdP tunnel manager (may be
// nil to disable tunneling).
func New(orch *orchestrator.Orchestrator, events *monitor.EventStore, auditStore *audit.Store, local *nodeagent.API, tunnel *TunnelManager, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{orch: orch, events: events, audit: auditStore, local: local, tunnel: tunnel, log: log}
}

// TunnelManager returns the reverse IdP tunnel manager (nil if not enabled).
// Worker main wires the local /idp-proxy/ HTTP handler to it.
func (s *Server) TunnelManager() *TunnelManager { return s.tunnel }

// Register attaches the service to a *grpc.Server (called from main).
func (s *Server) Register(srv *grpc.Server) {
	pb.RegisterManagementServiceServer(srv, s)
}

// ---- liveness ----

// Ping reports liveness together with the state of this Worker's tunnel pool.
// The pool numbers let the management server's tunnel watchdog tell "worker
// reachable" from "worker reachable AND holding the streams the server
// opened" — after the 2026-11-29 rc-internet restart the worker answered
// pings over a fresh connection while its pool was empty and the server's
// 16 streams sat on a connection a proxy kept looking alive.
func (s *Server) Ping(ctx context.Context, _ *pb.Empty) (*pb.Pong, error) {
	pong := &pb.Pong{Status: "ok"}
	if s.tunnel != nil {
		pong.TunnelEnabled = true
		pong.TunnelAttached = int32(s.tunnel.Health().Attached)
	}
	return pong, nil
}

func (s *Server) Self(ctx context.Context, _ *pb.Empty) (*pb.SelfInfo, error) {
	si, err := s.orch.Self(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &pb.SelfInfo{
		NodeId:       si.NodeID,
		Hostname:     si.Hostname,
		Role:         si.Role,
		Leader:       si.Leader,
		State:        si.State,
		SwarmManager: si.SwarmManager,
		Addr:         si.Addr,
	}, nil
}

// ---- workload read ----

func (s *Server) DiffConfig(ctx context.Context, req *pb.DiffConfigRequest) (*pb.DiffConfigResponse, error) {
	if len(req.GetStoredConfig()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "stored_config is empty")
	}
	// Pre-validate the stored body so a config-store snapshot that predates a
	// contract change reports InvalidArgument (not a confusing NotFound).
	if _, err := config.LoadBytes("deploy.yaml", req.GetStoredConfig()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "stored config invalid under current contract: "+err.Error())
	}
	res, err := s.orch.DiffConfig(ctx, req.GetName(), req.GetStoredConfig())
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	out := &pb.DiffConfigResponse{Drifted: res.Drifted, LiveYaml: res.LiveYAML}
	for _, e := range res.Entries {
		out.Entries = append(out.Entries, &pb.DiffEntry{Path: e.Path, Stored: e.Stored, Live: e.Live})
	}
	return out, nil
}

func (s *Server) ListServices(ctx context.Context, req *pb.ListServicesRequest) (*pb.ListServicesResponse, error) {
	svcs, err := s.orch.ListServices(ctx, req.GetLabel())
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	raw, err := json.Marshal(svcs)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.ListServicesResponse{ServicesJson: raw}, nil
}

func (s *Server) GetService(ctx context.Context, req *pb.GetServiceRequest) (*pb.ServiceDetail, error) {
	d, err := s.orch.Inspect(ctx, req.GetName())
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	svcJSON, _ := json.Marshal(d.Service)
	tasksJSON, _ := json.Marshal(d.Tasks)
	// Reverse-translate the live spec into config YAML so the edit dialog
	// prefills reality, not a stale snapshot; a save-without-changes then
	// hits Update's no-op guard instead of rolling the service.
	cfgYaml := ""
	if cfg, rerr := orchestrator.ReverseTranslateResolved(ctx, s.orch.Engine(), d.Service); rerr == nil {
		if b, merr := yaml.Marshal(cfg); merr == nil {
			cfgYaml = string(b)
		} else {
			s.log.Warn("reverse config marshal", "service", req.GetName(), "err", merr)
		}
	} else {
		s.log.Warn("reverse translate for prefill", "service", req.GetName(), "err", rerr)
	}
	return &pb.ServiceDetail{
		ServiceJson: svcJSON,
		TasksJson:   tasksJSON,
		Running:     int32(d.Running),
		Desired:     int32(d.Desired),
		Healthy:     int32(d.Healthy),
		ConfigYaml:  cfgYaml,
	}, nil
}

// ---- workload write (with leader forwarding) ----

// leaderClient returns an internal gRPC client to the swarm leader's
// management service, used to forward write RPCs when this instance is not the
// leader. The connection is cached per leader address and rebuilt on leadership
// changes. The incoming bearer token is propagated so the leader authenticates
// the forwarded call with the same actor. Returns (client, true, nil) when
// forwarding applies; (nil, false, nil) when this instance IS the leader (or
// leadership is unknown) so the caller handles the RPC locally.
func (s *Server) leaderClient(ctx context.Context) (pb.ManagementServiceClient, bool, error) {
	// A forwarded write must be handled here, never re-forwarded: with a
	// broken swarm advertise addr (0.0.0.0, clusters initialized without
	// --advertise-addr) the resolved leader address dials back to this very
	// host and forwarding would loop until the deadline.
	if forwardedFromLeader(ctx) {
		return nil, false, nil
	}
	leader, err := s.orch.AmILeader(ctx)
	if err != nil || leader {
		return nil, false, nil // we are leader (or unknown): handle locally
	}
	addr, err := s.orch.LeaderGRPCAddr(ctx)
	if err != nil {
		return nil, true, status.Error(codes.Unavailable, "resolve leader: "+err.Error())
	}
	if host, _, serr := net.SplitHostPort(addr); serr == nil && unspecifiedHost(host) {
		// Dialing an unspecified address lands on loopback — i.e. this very
		// instance — looping the write. A manager executes swarm writes
		// through its own daemon (raft is reached over the swarm ports, not
		// this gRPC), so handling locally is correct; a plain worker-role
		// node has no control plane and must fail loudly instead.
		if s.orch.IsSwarmManager(ctx) {
			return nil, false, nil
		}
		return nil, true, status.Errorf(codes.Unavailable,
			"swarm leader advertise addr is %q (unspecified); cannot forward write from a non-manager node", addr)
	}
	// Propagate the incoming token to the leader.
	token := tokenFromContext(ctx)

	s.leaderMu.Lock()
	defer s.leaderMu.Unlock()
	if s.leaderConn != nil && s.leaderAddr == addr {
		return pb.NewManagementServiceClient(s.leaderConn), true, nil
	}
	// Leadership changed (or first call): rebuild the connection.
	if s.leaderConn != nil {
		_ = s.leaderConn.Close()
		s.leaderConn = nil
	}
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, true, status.Error(codes.Unavailable, "dial leader "+addr+": "+err.Error())
	}
	s.leaderConn = conn
	s.leaderAddr = addr
	s.leaderToken = token
	return pb.NewManagementServiceClient(conn), true, nil
}

// forwardedMetaKey marks write RPCs that already traversed a leader forward.
const forwardedMetaKey = "x-opsguard-forwarded"

// forwardedFromLeader reports whether the incoming RPC carries the forward
// marker (see forwardCtx).
func forwardedFromLeader(ctx context.Context) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	return len(md.Get(forwardedMetaKey)) > 0
}

// unspecifiedHost reports whether host cannot be dialed meaningfully: swarm
// stores "0.0.0.0" (or "::") for nodes whose advertise addr was never pinned
// to a real interface address.
func unspecifiedHost(host string) bool {
	if host == "" || host == "0.0.0.0" || host == "::" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return true
	}
	return false
}

// Close releases the cached leader-forwarding connection (called on shutdown).
func (s *Server) Close() error {
	s.leaderMu.Lock()
	defer s.leaderMu.Unlock()
	if s.leaderConn != nil {
		err := s.leaderConn.Close()
		s.leaderConn = nil
		return err
	}
	return nil
}

// Shutdown ends every long-lived stream this server serves — the
// reverse-tunnel pool, the event/audit subscriptions, log follows — so that
// the management server sees them close (and reopens them against the next
// instance) and grpc.Server.GracefulStop can return. Those handlers only end
// when the *client* closes the stream, so without this call GracefulStop
// waits forever, the orchestrator's stop grace expires and the process is
// SIGKILLed with the streams still open. A killed process leaves the kernel
// to close the sockets, which an h2 proxy in between (the rc-internet 网闸)
// does not propagate: the server's pool then stays stuck on a dead connection
// and the registry relay answers 502 until the server is restarted. Ending
// the streams while the process is alive carries the close frames through the
// proxy explicitly. Idempotent.
func (s *Server) Shutdown() {
	s.stopOnce.Do(func() { close(s.stopping()) })
	if s.tunnel != nil {
		s.tunnel.Detach()
	}
}

// stopping returns the channel closed by Shutdown (created on first use so a
// zero-value Server keeps working).
func (s *Server) stopping() chan struct{} {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stop == nil {
		s.stop = make(chan struct{})
	}
	return s.stop
}

// streamCtx derives a stream's working context: it ends when the stream's own
// context does or when the server is shutting down, whichever comes first.
// The caller must cancel it so the watcher goroutine is released. A server
// that is already shutting down yields an already-cancelled context, so the
// handler's first ctx.Err() check never races the watcher.
func (s *Server) streamCtx(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := s.stopping()
	select {
	case <-stop:
		cancel()
	default:
		go func() {
			select {
			case <-stop:
			case <-ctx.Done():
			}
			cancel()
		}()
	}
	return ctx, cancel
}

// tokenFromContext extracts the bearer token from incoming gRPC metadata.
func tokenFromContext(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	for _, v := range md.Get("authorization") {
		if t := strings.TrimPrefix(v, "Bearer "); t != v {
			return t
		}
	}
	return ""
}

// forwardCtx returns ctx marked as forwarded (loop guard) with the leader
// token attached as outgoing metadata.
func (s *Server) forwardCtx(ctx context.Context) context.Context {
	ctx = metadata.AppendToOutgoingContext(ctx, forwardedMetaKey, "1")
	if s.leaderToken != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+s.leaderToken)
	}
	return ctx
}

func (s *Server) Deploy(ctx context.Context, req *pb.DeployRequest) (*pb.Operation, error) {
	if lc, fwd, err := s.leaderClient(ctx); fwd {
		if err != nil {
			return nil, err
		}
		op, ferr := lc.Deploy(s.forwardCtx(ctx), req)
		return op, wrapLeaderErr(ferr)
	}
	cfg, err := decodeConfig(req.GetConfigBody(), req.GetIsJson())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	op, err := s.orch.Deploy(ctx, cfg)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return opSnap(op), nil
}

func (s *Server) Update(ctx context.Context, req *pb.UpdateRequest) (*pb.Operation, error) {
	if lc, fwd, err := s.leaderClient(ctx); fwd {
		if err != nil {
			return nil, err
		}
		op, ferr := lc.Update(s.forwardCtx(ctx), req)
		return op, wrapLeaderErr(ferr)
	}
	cfg, err := decodeConfig(req.GetConfigBody(), req.GetIsJson())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	op, err := s.orch.Update(ctx, req.GetName(), cfg)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return opSnap(op), nil
}

func (s *Server) Scale(ctx context.Context, req *pb.ScaleRequest) (*pb.Operation, error) {
	if lc, fwd, err := s.leaderClient(ctx); fwd {
		if err != nil {
			return nil, err
		}
		op, ferr := lc.Scale(s.forwardCtx(ctx), req)
		return op, wrapLeaderErr(ferr)
	}
	op, err := s.orch.Scale(ctx, req.GetName(), req.GetReplicas())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return opSnap(op), nil
}

func (s *Server) Restart(ctx context.Context, req *pb.RestartRequest) (*pb.Operation, error) {
	if lc, fwd, err := s.leaderClient(ctx); fwd {
		if err != nil {
			return nil, err
		}
		op, ferr := lc.Restart(s.forwardCtx(ctx), req)
		return op, wrapLeaderErr(ferr)
	}
	op, err := s.orch.Restart(ctx, req.GetName())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return opSnap(op), nil
}

func (s *Server) Remove(ctx context.Context, req *pb.RemoveRequest) (*pb.Operation, error) {
	if lc, fwd, err := s.leaderClient(ctx); fwd {
		if err != nil {
			return nil, err
		}
		op, ferr := lc.Remove(s.forwardCtx(ctx), req)
		return op, wrapLeaderErr(ferr)
	}
	op, err := s.orch.Remove(ctx, req.GetName())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return opSnap(op), nil
}

func (s *Server) DistributeImage(ctx context.Context, req *pb.DistributeImageRequest) (*pb.Operation, error) {
	if lc, fwd, err := s.leaderClient(ctx); fwd {
		if err != nil {
			return nil, err
		}
		op, ferr := lc.DistributeImage(s.forwardCtx(ctx), req)
		return op, wrapLeaderErr(ferr)
	}
	op, err := s.orch.DistributeImage(ctx, req.GetImage(), req.GetService(), req.GetAllNodes())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return opSnap(op), nil
}

func (s *Server) GetOperation(ctx context.Context, req *pb.GetOperationRequest) (*pb.Operation, error) {
	op, ok := s.orch.GetOperation(req.GetId())
	if !ok {
		return nil, status.Error(codes.NotFound, "operation "+req.GetId()+" not found")
	}
	return opSnap(&op), nil
}

// ---- nodes / host ----

func (s *Server) ListNodes(ctx context.Context, _ *pb.Empty) (*pb.ListNodesResponse, error) {
	views, err := s.orch.ListNodesView(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	// 轻量宿主机统计 fan-out：HostStats 每节点 ~1s（/proc 双快照，节点侧
	// 5s 缓存），并发执行、单节点 3s 硬超时，总耗时 ≈1-1.5s。超时/失败的
	// 节点保持 reachable=false（与 WatchNodeStats 流式路径同一语义）。
	//
	// 修复：此前本 RPC 只返回 ListNodesView 基础视图——reachable 恒为
	// false、统计恒为 0（统计被移到流式路径后遗留）。MCP node_list、UI
	// 首屏和服务端 nodes 缓存都消费本 RPC，于是健康集群被持续显示成
	// 「全部节点离线/0 容器」，诱发误判（见 2026-12-08 自然灾害集群排障）。
	statsDone := make(chan struct{})
	go func() {
		defer close(statsDone)
		s.orch.StreamNodeStats(ctx, views, 3*time.Second, func(st orchestrator.NodeViewStats) {
			for i := range views {
				if views[i].ID != st.NodeID {
					continue
				}
				// 每个节点 ID 只有一个 emitter 写对应下标，无数据竞争
				//（与 nodeagent.LocalStats 的并发写同一约定）。
				views[i].Reachable = st.Reachable
				views[i].CPUPercent = st.CPUPercent
				views[i].MemPercent = st.MemPercent
				views[i].MemBytes = st.MemTotal
				views[i].ContainerCount = st.ContainerCount
				return
			}
		})
	}()
	select {
	case <-ctx.Done():
		// 调用方先到超时：等 fan-out 收尾（3s 预算硬约束，不会久挂）再
		// 读 views，避免与仍在写入的 emitter 竞争；结果随后被丢弃。
		<-statsDone
	case <-statsDone:
	}
	nodes := make([]*pb.Node, 0, len(views))
	for _, v := range views {
		nodes = append(nodes, nodeViewToPB(v))
	}
	return &pb.ListNodesResponse{Nodes: nodes}, nil
}

// nodeViewToPB maps an orchestrator NodeView to the pb Node. Shared by
// ListNodes (base) and WatchNodeStats (init event).
func nodeViewToPB(v orchestrator.NodeView) *pb.Node {
	return &pb.Node{
		Id:             v.ID,
		Hostname:       v.Hostname,
		Role:           v.Role,
		State:          v.State,
		Availability:   v.Availability,
		Addr:           v.Addr,
		Leader:         v.Leader,
		ManagerReach:   v.ManagerReach,
		Reachable:      v.Reachable,
		CpuCores:       v.CPUCores,
		MemBytes:       v.MemBytes,
		CpuPercent:     v.CPUPercent,
		MemPercent:     v.MemPercent,
		ContainerCount: int32(v.ContainerCount),
	}
}

// WatchNodeStats streams the base node list (kind="init", emitted immediately
// with NO stats fan-out so the UI renders right away) followed by per-node
// updates (kind="node") as each node's stats sample completes. Per-node
// samples run concurrently with a bounded 8s timeout, so a slow/unreachable
// node emits a reachable=false update at 8s instead of blocking the others.
//
// The stream LOOPS: it re-samples every nodeStatsRefreshInterval and keeps
// pushing "node" updates so the node cards stay live, until the client
// disconnects. A "init" (full base list) is re-sent only when the node ID set
// changes (nodes added/removed) — re-sending it every tick would wipe the
// stats fields the UI just filled and cause flicker. Backs the server-side
// SSE /nodes/stream endpoint.
func (s *Server) WatchNodeStats(_ *pb.WatchNodeStatsRequest, stream pb.ManagementService_WatchNodeStatsServer) error {
	ctx := stream.Context()

	// gRPC ServerStream.Send is not safe for concurrent calls; serialize the
	// per-node emissions (StreamNodeStats fans out concurrently).
	var sendMu sync.Mutex
	sendUpdate := func(u *pb.NodeStatsUpdate) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(u)
	}
	sample := func(views []orchestrator.NodeView) {
		s.orch.StreamNodeStats(ctx, views, 8*time.Second, func(st orchestrator.NodeViewStats) {
			_ = sendUpdate(&pb.NodeStatsUpdate{
				Kind:           "node",
				NodeId:         st.NodeID,
				Reachable:      st.Reachable,
				CpuPercent:     st.CPUPercent,
				MemPercent:     st.MemPercent,
				MemUsage:       st.MemUsage,
				MemLimit:       st.MemTotal,
				ContainerCount: int32(st.ContainerCount),
			})
		})
	}

	// Initial base list + first stats round.
	views, err := s.orch.ListNodesView(ctx)
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	if err := sendUpdate(initUpdate(views)); err != nil {
		return err
	}
	lastKey := nodeSetKey(views)
	sample(views)

	// Periodic refresh until the client disconnects (ctx cancels).
	ticker := time.NewTicker(nodeStatsRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		views, err := s.orch.ListNodesView(ctx)
		if err != nil {
			continue
		}
		if key := nodeSetKey(views); key != lastKey {
			lastKey = key
			if err := sendUpdate(initUpdate(views)); err != nil {
				return err
			}
		}
		sample(views)
	}
}

// nodeStatsRefreshInterval is how often WatchNodeStats re-samples each node.
const nodeStatsRefreshInterval = 10 * time.Second

// initUpdate builds the kind="init" message carrying the base node list (no
// stats) — emitted on connect and whenever the swarm node set changes.
func initUpdate(views []orchestrator.NodeView) *pb.NodeStatsUpdate {
	nodes := make([]*pb.Node, len(views))
	for i, v := range views {
		nodes[i] = nodeViewToPB(v)
	}
	return &pb.NodeStatsUpdate{Kind: "init", Nodes: nodes}
}

// nodeSetKey is a stable signature of the node ID set, used to detect topology
// changes between refresh ticks so "init" is only re-sent when nodes are
// added/removed (avoiding UI flicker on every tick).
func nodeSetKey(views []orchestrator.NodeView) string {
	ids := make([]string, len(views))
	for i, v := range views {
		ids[i] = v.ID
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

func (s *Server) NodeStats(ctx context.Context, _ *pb.Empty) (*pb.NodeStatsResponse, error) {
	// NodeStats reads the LOCAL node's container stats via nodeagent (same
	// collection logic as GET /api/v1/local/stats).
	stats, err := s.local.LocalStats(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	resp := &pb.NodeStatsResponse{Node: stats.Node}
	for _, c := range stats.Containers {
		resp.Containers = append(resp.Containers, &pb.ContainerStat{
			ContainerId: c.ContainerID,
			Service:     c.Service,
			TaskId:      c.TaskID,
			CpuPercent:  c.CPUPercent,
			MemPercent:  c.MemPercent,
			MemUsage:    c.MemUsage,
			MemLimit:    c.MemLimit,
		})
	}
	// Host-level (宿主机) usage — the node card / monitor tab read these.
	resp.HostCpuPercent = stats.HostCPUPercent
	resp.HostMemPercent = stats.HostMemPercent
	resp.HostMemTotal = stats.HostMemTotal
	resp.HostMemUsed = stats.HostMemUsed
	resp.HostCpuCores = int32(stats.HostCPUCores)
	return resp, nil
}

// NodeContainers lists every container on the target node (swarm tasks +
// standalone docker run containers, e.g. r-nacos/grafana/nginxwebui).
func (s *Server) NodeContainers(ctx context.Context, req *pb.NodeContainersRequest) (*pb.NodeContainersResponse, error) {
	addr, err := s.orch.ResolveNodeAddr(ctx, req.GetNodeId())
	if err != nil {
		if orchestrator.NodeNotFound(err) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	cs, err := s.orch.NodeClientByAddr(addr).Containers(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	resp := &pb.NodeContainersResponse{Containers: make([]*pb.ContainerInfo, 0, len(cs))}
	for _, c := range cs {
		resp.Containers = append(resp.Containers, &pb.ContainerInfo{
			Id:      c.ID,
			Name:    c.Name,
			Image:   c.Image,
			State:   c.State,
			Type:    c.Type,
			Service: c.Service,
			Ports:   c.Ports,
		})
	}
	return resp, nil
}

// RestartContainer restarts a container on the target node (standalone
// docker run containers are invisible to swarm-service views, so the
// management plane triggers container restarts through this RPC).
func (s *Server) RestartContainer(ctx context.Context, req *pb.ContainerActionRequest) (*pb.ContainerActionResult, error) {
	addr, err := s.orch.ResolveNodeAddr(ctx, req.GetNodeId())
	if err != nil {
		if orchestrator.NodeNotFound(err) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if err := s.orch.NodeClientByAddr(addr).RestartContainer(ctx, req.GetContainer()); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &pb.ContainerActionResult{Node: addr, Container: req.GetContainer(), Ok: true}, nil
}

func (s *Server) NodeProcesses(ctx context.Context, req *pb.NodeProcessesRequest) (*pb.ProcessesResponse, error) {
	addr, err := s.orch.ResolveNodeAddr(ctx, req.GetNodeId())
	if err != nil {
		if orchestrator.NodeNotFound(err) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	procs, err := s.orch.NodeClientByAddr(addr).Processes(ctx, req.GetTop(), fmt.Sprintf("%d", req.GetLimit()), req.GetFilter())
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	resp := &pb.ProcessesResponse{Node: procs.Node, Total: int32(procs.Total)}
	for _, p := range procs.Processes {
		resp.Processes = append(resp.Processes, &pb.ProcessInfo{
			Pid:        int32(p.PID),
			Name:       p.Name,
			Cmdline:    p.Cmdline,
			State:      p.State,
			MemKb:      p.MemKB,
			CpuPercent: p.CPUPercent,
		})
	}
	return resp, nil
}

// ---- probes ----

func (s *Server) CheckPort(ctx context.Context, req *pb.CheckPortRequest) (*pb.PortCheckResult, error) {
	addr, err := s.orch.ResolveNodeAddr(ctx, req.GetNodeId())
	if err != nil {
		if orchestrator.NodeNotFound(err) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	res, err := s.orch.NodeClientByAddr(addr).CheckPort(ctx, req.GetHost(), fmt.Sprintf("%d", req.GetPort()), req.GetTimeout())
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &pb.PortCheckResult{
		Node: res.Node, Host: res.Host, Port: res.Port, Ok: res.OK,
		LatencyMs: res.LatencyMS, Error: res.Error,
	}, nil
}

func (s *Server) CheckHTTP(ctx context.Context, req *pb.CheckHTTPRequest) (*pb.HTTPCheckResult, error) {
	addr, err := s.orch.ResolveNodeAddr(ctx, req.GetNodeId())
	if err != nil {
		if orchestrator.NodeNotFound(err) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	httpReq := orchestrator.HTTPCheckRequest{
		URL:            req.GetUrl(),
		Method:         req.GetMethod(),
		Headers:        req.GetHeaders(),
		ExpectedStatus: ints32ToInts(req.GetExpectedStatus()),
		ExpectedBody:   req.GetExpectedBody(),
		Timeout:        req.GetTimeout(),
	}
	res, err := s.orch.NodeClientByAddr(addr).CheckHTTP(ctx, httpReq)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &pb.HTTPCheckResult{
		Node: res.Node, Url: res.URL, Ok: res.OK, Status: int32(res.Status),
		LatencyMs: res.LatencyMS, Error: res.Error,
	}, nil
}

func (s *Server) CheckFlow(ctx context.Context, req *pb.CheckFlowRequest) (*pb.FlowCheckResult, error) {
	addr, err := s.orch.ResolveNodeAddr(ctx, req.GetNodeId())
	if err != nil {
		if orchestrator.NodeNotFound(err) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	var steps []orchestrator.FlowStep
	for _, st := range req.GetSteps() {
		steps = append(steps, orchestrator.FlowStep{
			Name: st.GetName(), URL: st.GetUrl(), Method: st.GetMethod(),
			Headers: st.GetHeaders(), Body: st.GetBody(),
			ExpectStatus: ints32ToInts(st.GetExpectStatus()), ExpectBody: st.GetExpectBody(),
			Extract: st.GetExtract(),
		})
	}
	flowReq := orchestrator.FlowCheckRequest{Steps: steps, Vars: req.GetVars(), Timeout: req.GetTimeout()}
	res, err := s.orch.NodeClientByAddr(addr).CheckFlow(ctx, flowReq)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	out := &pb.FlowCheckResult{
		Node: res.Node, Ok: res.OK, FailedStep: res.FailedStep,
		LatencyMs: res.LatencyMS, Error: res.Error,
	}
	for _, sr := range res.Steps {
		out.Steps = append(out.Steps, &pb.FlowStepResult{
			Name: sr.Name, Ok: sr.OK, Status: int32(sr.Status),
			LatencyMs: sr.LatencyMS, Extracted: sr.Extracted, Error: sr.Error,
		})
	}
	return out, nil
}

// ---- events / audit point queries ----

func (s *Server) ListEvents(ctx context.Context, req *pb.ListEventsRequest) (*pb.ListEventsResponse, error) {
	evs := s.events.List(req.GetService(), monitor.EventType(req.GetType()), req.GetAfterSeq(), int(req.GetLimit()))
	raw, err := json.Marshal(evs)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.ListEventsResponse{EventsJson: raw}, nil
}

func (s *Server) ListAudit(ctx context.Context, req *pb.ListAuditRequest) (*pb.ListAuditResponse, error) {
	entries := s.audit.List(audit.Action(req.GetAction()), int(req.GetLimit()))
	raw, err := json.Marshal(entries)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.ListAuditResponse{EntriesJson: raw}, nil
}

// ---- helpers ----

// decodeConfig parses a YAML/JSON config body into a *config.Config, mirroring
// the HTTP decodeConfig helper. isJson selects the format hint.
func decodeConfig(body []byte, isJson bool) (*config.Config, error) {
	if len(body) == 0 {
		return nil, fmt.Errorf("config body is empty")
	}
	name := "deploy.yaml"
	if isJson {
		name = "deploy.json"
	}
	return config.LoadBytes(name, body)
}

// opSnap converts an orchestrator Operation into the protobuf Operation. The
// orchestrator returns a snapshot-safe copy via GetOperation; Deploy etc.
// return pointers to live objects guarded by an internal mutex, so we read
// through the snapshot path.
func opSnap(op *orchestrator.Operation) *pb.Operation {
	if op == nil {
		return nil
	}
	// Use the store's snapshot mechanism to get a concurrency-safe copy.
	snap := orchestrator.SnapshotOperation(op)
	out := &pb.Operation{
		Id:        snap.ID,
		Type:      string(snap.Type),
		Service:   snap.Service,
		Status:    string(snap.Status),
		StartedAt: snap.StartedAt.Format(time.RFC3339Nano),
		Steps:     snap.Steps,
		Replicas:  snap.Replicas,
		Mode:      snap.Mode,
		ServiceId: snap.ServiceID,
		Error:     snap.Error,
	}
	if snap.FinishedAt != nil {
		out.FinishedAt = snap.FinishedAt.Format(time.RFC3339Nano)
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// wrapLeaderErr converts a leader-forwarding gRPC error. A nil error passes
// through; gRPC status errors propagate as-is (preserving the leader's code);
// non-status errors become Unavailable (the leader connection broke).
func wrapLeaderErr(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Unavailable, "leader forward: "+err.Error())
}

// ints32ToInts converts a protobuf int32 slice to a Go int slice (Docker check
// types use []int for status codes).
func ints32ToInts(in []int32) []int {
	if len(in) == 0 {
		return nil
	}
	out := make([]int, len(in))
	for i, v := range in {
		out[i] = int(v)
	}
	return out
}

// ---- idp reverse tunnel ----

// Tunnel delegates to the TunnelManager. The management server opens this
// stream; the Worker's local /idp-proxy/ HTTP handler forwards IdP requests
// over it (Send) and receives paired responses (Recv inside the manager).
func (s *Server) Tunnel(stream pb.ManagementService_TunnelServer) error {
	if s.tunnel == nil {
		return status.Error(codes.Unavailable, "idp tunnel not enabled on this worker")
	}
	return s.tunnel.Tunnel(stream)
}

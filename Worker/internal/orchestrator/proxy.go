package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// WorkerPort is the default HTTP port every node-role worker listens on. The
// manager proxies to node workers through this port; when workers listen on a
// custom port, override it via Orchestrator.SetWorkerPort.
const WorkerPort = "8080"

// NodeClient talks to a node-role worker's local API over HTTP.
type NodeClient struct {
	base  string
	hc    *http.Client
	token string // bearer token sent on every request when the node worker enforces auth
	// hcPull has no client-side timeout: image pulls legitimately run for
	// minutes (large layers over the registry tunnel), so they are bounded by
	// the request context instead.
	hcPull *http.Client
	// hcFlow likewise has no client-side timeout: a flow transaction's total
	// duration is steps × per-step timeout, budgeted by the manager's gRPC
	// context and carried through to the node agent via the request context.
	hcFlow *http.Client
}

// NewNodeClient builds a client for a node worker at the given address
// (host or IP; the port is added if absent — the optional port argument
// overrides the default WorkerPort). token is forwarded as
// "Authorization: Bearer <token>" on each call; pass "" for auth-disabled
// clusters.
func NewNodeClient(addr, token string, port ...string) *NodeClient {
	base := addr
	if !hasPort(base) {
		p := WorkerPort
		if len(port) > 0 && port[0] != "" {
			p = port[0]
		}
		base = addr + ":" + p
	}
	if !hasScheme(base) {
		base = "http://" + base
	}
	return &NodeClient{
		base:   base,
		hc:     &http.Client{Timeout: 15 * time.Second},
		hcPull: &http.Client{},
		hcFlow: &http.Client{},
		token:  token,
	}
}

// withAuth sets the bearer header on a request when a token is configured.
func (n *NodeClient) withAuth(req *http.Request) {
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
}

// NodeStats is the response shape of GET /api/v1/local/stats.
type NodeStats struct {
	Node           string              `json:"node"`
	Containers     []NodeContainerStat `json:"containers"`
	HostCPUPercent float64             `json:"hostCpuPercent,omitempty"`
	HostMemPercent float64             `json:"hostMemPercent,omitempty"`
	HostMemTotal   uint64              `json:"hostMemTotalBytes,omitempty"`
	HostMemUsed    uint64              `json:"hostMemUsedBytes,omitempty"`
	HostCPUCores   int                 `json:"hostCpuCores,omitempty"`
	ContainerCount int                 `json:"containerCount,omitempty"`
}

// HostStats is the lightweight host-only response of GET
// /api/v1/local/host-stats (no per-container breakdown). The streaming
// node-card path uses this so a slow/container-heavy node can't block the
// others — the full LocalStats per-container double-snapshot is skipped.
type HostStats struct {
	HostCPUPercent float64 `json:"hostCpuPercent,omitempty"`
	HostMemPercent float64 `json:"hostMemPercent,omitempty"`
	HostMemTotal   uint64  `json:"hostMemTotalBytes,omitempty"`
	HostMemUsed    uint64  `json:"hostMemUsedBytes,omitempty"`
	HostCPUCores   int     `json:"hostCpuCores,omitempty"`
	ContainerCount int     `json:"containerCount,omitempty"`
}

// NodeContainerStat mirrors nodeagent.containerStat.
type NodeContainerStat struct {
	ContainerID string  `json:"containerId"`
	Service     string  `json:"service,omitempty"`
	TaskID      string  `json:"taskId,omitempty"`
	CPUPercent  float64 `json:"cpuPercent"`
	MemPercent  float64 `json:"memPercent"`
	MemUsage    uint64  `json:"memUsageBytes"`
	MemLimit    uint64  `json:"memLimitBytes"`
}

// ExecResult is the response of POST /api/v1/local/exec.
type ExecResult struct {
	ContainerID string `json:"containerId"`
	ExitCode    int    `json:"exitCode"`
	Output      string `json:"output"`
}

// HostResult is the response of POST /api/v1/local/host.
type HostResult struct {
	Node      string `json:"node"`
	ExitCode  int    `json:"exitCode"`
	Output    string `json:"output"`
	ElapsedMS int64  `json:"elapsedMs"`
}

// ProcessInfo mirrors nodeagent.processInfo (GET /api/v1/local/processes).
type ProcessInfo struct {
	PID        int     `json:"pid"`
	Name       string  `json:"name"`
	Cmdline    string  `json:"cmdline,omitempty"`
	State      string  `json:"state"`
	MemKB      uint64  `json:"memKb"`
	CPUPercent float64 `json:"cpuPercent"`
}

// ProcessesResp is the response of GET /api/v1/local/processes.
type ProcessesResp struct {
	Node      string        `json:"node"`
	Total     int           `json:"total"`
	Processes []ProcessInfo `json:"processes"`
}

// PortCheckResult mirrors nodeagent.portCheckResp.
type PortCheckResult struct {
	Node      string `json:"node"`
	Host      string `json:"host"`
	Port      string `json:"port"`
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latencyMs"`
	Error     string `json:"error,omitempty"`
}

// HTTPCheckRequest mirrors nodeagent.httpCheckReq.
type HTTPCheckRequest struct {
	URL            string            `json:"url"`
	Method         string            `json:"method,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	ExpectedStatus []int             `json:"expectedStatus,omitempty"`
	ExpectedBody   string            `json:"expectedBody,omitempty"`
	Timeout        string            `json:"timeout,omitempty"`
}

// HTTPCheckResult mirrors nodeagent.httpCheckResp.
type HTTPCheckResult struct {
	Node      string `json:"node"`
	URL       string `json:"url"`
	OK        bool   `json:"ok"`
	Status    int    `json:"status"`
	LatencyMS int64  `json:"latencyMs"`
	Error     string `json:"error,omitempty"`
}

// FlowStep mirrors nodeagent.flowStepReq（多步 HTTP 事务探测的一个步骤）。
type FlowStep struct {
	Name         string            `json:"name"`
	URL          string            `json:"url"`
	Method       string            `json:"method,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Body         string            `json:"body,omitempty"`
	ExpectStatus []int             `json:"expectStatus,omitempty"`
	ExpectBody   string            `json:"expectBody,omitempty"`
	Extract      map[string]string `json:"extract,omitempty"` // var -> "$.json.path" 或 "re:正则"
}

// FlowCheckRequest mirrors nodeagent.flowReq。
type FlowCheckRequest struct {
	Steps   []FlowStep        `json:"steps"`
	Vars    map[string]string `json:"vars,omitempty"`
	Timeout string            `json:"timeout,omitempty"`
}

// FlowStepResult mirrors nodeagent.flowStepResp（提取值不回显，只有变量名）。
type FlowStepResult struct {
	Name      string   `json:"name"`
	OK        bool     `json:"ok"`
	Status    int      `json:"status"`
	LatencyMS int64    `json:"latencyMs"`
	Extracted []string `json:"extracted,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// FlowCheckResult mirrors nodeagent.flowResp。
type FlowCheckResult struct {
	Node       string           `json:"node"`
	OK         bool             `json:"ok"`
	Steps      []FlowStepResult `json:"steps"`
	FailedStep string           `json:"failedStep,omitempty"`
	LatencyMS  int64            `json:"latencyMs"`
	Error      string           `json:"error,omitempty"`
}

// Processes fetches the node's host process list (top=cpu|mem, limit=N;
// filter matches name/cmdline substring, case-insensitive).
func (n *NodeClient) Processes(ctx context.Context, top, limit, filter string) (ProcessesResp, error) {
	q := url.Values{}
	if top != "" {
		q.Set("top", top)
	}
	if limit != "" {
		q.Set("limit", limit)
	}
	if filter != "" {
		q.Set("filter", filter)
	}
	path := "/api/v1/local/processes"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out ProcessesResp
	if err := n.getJSON(ctx, path, &out); err != nil {
		return ProcessesResp{}, err
	}
	return out, nil
}

// Containers lists every container on the node (swarm tasks + standalone
// docker run containers) via GET /api/v1/local/containers.
func (n *NodeClient) Containers(ctx context.Context) ([]NodeContainerInfo, error) {
	var out struct {
		Node       string              `json:"node"`
		Containers []NodeContainerInfo `json:"containers"`
	}
	if err := n.getJSON(ctx, "/api/v1/local/containers", &out); err != nil {
		return nil, err
	}
	return out.Containers, nil
}

// NodeContainerInfo mirrors nodeagent.ContainerInfo (GET /api/v1/local/containers).
type NodeContainerInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Image   string `json:"image"`
	State   string `json:"state"`
	Type    string `json:"type"`    // service | standalone
	Service string `json:"service"` // swarm service name when type=service
	Ports   string `json:"ports"`
}

// ContainerHealthResp mirrors nodeagent.containersHealthResp (POST
// /api/v1/local/containers/health).
type ContainerHealthResp struct {
	Node   string            `json:"node"`
	Health map[string]string `json:"health"` // containerID -> healthy|unhealthy|starting
}

// ContainerHealth batch-queries container health on the node (one round trip
// per node when aggregating a service's healthy count across the swarm).
// Containers without a healthcheck or that failed to inspect are absent from
// the map; the caller treats any missing id as not healthy.
func (n *NodeClient) ContainerHealth(ctx context.Context, ids []string) (map[string]string, error) {
	var out ContainerHealthResp
	if err := n.postJSON(ctx, "/api/v1/local/containers/health", map[string][]string{"ids": ids}, &out); err != nil {
		return nil, err
	}
	return out.Health, nil
}

// RestartContainer restarts a container on the node via
// POST /api/v1/local/containers/restart (docker restart).
func (n *NodeClient) RestartContainer(ctx context.Context, name string) error {
	var out struct {
		Node      string `json:"node"`
		Container string `json:"container"`
		OK        bool   `json:"ok"`
		Message   string `json:"message,omitempty"`
	}
	if err := n.postJSON(ctx, "/api/v1/local/containers/restart", map[string]string{"name": name}, &out); err != nil {
		return err
	}
	if !out.OK {
		return fmt.Errorf("restart container %q: %s", name, out.Message)
	}
	return nil
}

// PullImageResp mirrors nodeagent.imagePullResp (POST
// /api/v1/local/images/pull).
type PullImageResp struct {
	Node    string `json:"node"`
	Image   string `json:"image"`
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

// PullImage pre-pulls an image on the node (docker pull through the node's
// local /v2 relay entry). Uses the unbounded client: the pull itself runs for
// minutes on first distribution; the caller bounds it via ctx.
func (n *NodeClient) PullImage(ctx context.Context, image string) (PullImageResp, error) {
	var out PullImageResp
	if err := n.postJSONPull(ctx, "/api/v1/local/images/pull", map[string]string{"image": image}, &out); err != nil {
		return PullImageResp{}, err
	}
	if !out.OK {
		return PullImageResp{}, fmt.Errorf("pull image %q: %s", image, out.Message)
	}
	return out, nil
}

// CheckPort runs an ad-hoc TCP probe from the node worker.
func (n *NodeClient) CheckPort(ctx context.Context, host, port, timeout string) (PortCheckResult, error) {
	q := url.Values{"host": {host}, "port": {port}}
	if timeout != "" {
		q.Set("timeout", timeout)
	}
	var out PortCheckResult
	if err := n.getJSON(ctx, "/api/v1/local/check/port?"+q.Encode(), &out); err != nil {
		return PortCheckResult{}, err
	}
	return out, nil
}

// CheckHTTP runs an ad-hoc HTTP probe from the node worker.
func (n *NodeClient) CheckHTTP(ctx context.Context, req HTTPCheckRequest) (HTTPCheckResult, error) {
	var out HTTPCheckResult
	if err := n.postJSON(ctx, "/api/v1/local/check/http", req, &out); err != nil {
		return HTTPCheckResult{}, err
	}
	return out, nil
}

// CheckFlow runs a multi-step HTTP transaction probe from the node worker.
// Unlike the single-probe calls it uses hcFlow (no fixed client timeout):
// the overall budget arrives via ctx from the manager, which sizes it from
// the request's steps × per-step timeout.
func (n *NodeClient) CheckFlow(ctx context.Context, req FlowCheckRequest) (FlowCheckResult, error) {
	var out FlowCheckResult
	if err := n.postJSONFlow(ctx, "/api/v1/local/check/flow", req, &out); err != nil {
		return FlowCheckResult{}, err
	}
	return out, nil
}

// containerCheckReq mirrors nodeagent.containerCheckReq (one-shot container
// probe with the service's DNS/hosts view).
type containerCheckReq struct {
	Image      string   `json:"image,omitempty"`
	Command    []string `json:"command,omitempty"`
	Env        []string `json:"env,omitempty"`
	DNS        []string `json:"dns,omitempty"`
	DNSSearch  []string `json:"dnsSearch,omitempty"`
	DNSOptions []string `json:"dnsOptions,omitempty"`
	ExtraHosts []string `json:"extraHosts,omitempty"`
	Timeout    string   `json:"timeout,omitempty"`
}

// ContainerCheckResult mirrors nodeagent.containerCheckResp.
type ContainerCheckResult struct {
	Node      string `json:"node"`
	OK        bool   `json:"ok"`
	ExitCode  int    `json:"exitCode"`
	Output    string `json:"output,omitempty"`
	LatencyMS int64  `json:"latencyMs"`
	Timeout   bool   `json:"timeout,omitempty"`
	Error     string `json:"error,omitempty"`
}

// CheckContainer runs a one-shot container probe on the node (the node worker
// creates it on its local engine). The node's ContainerCheckResult is returned
// even on probe-level failure (ok=false), with err only for transport issues.
func (n *NodeClient) CheckContainer(ctx context.Context, req containerCheckReq) (ContainerCheckResult, error) {
	var out ContainerCheckResult
	if err := n.postJSON(ctx, "/api/v1/local/check/container", req, &out); err != nil {
		return ContainerCheckResult{}, err
	}
	return out, nil
}

// DNSResolverResp mirrors nodeagent.dnsResolverResp (host /etc/resolv.conf
// nameservers — the deploy precheck's input).
type DNSResolverResp struct {
	Node        string   `json:"node"`
	Nameservers []string `json:"nameservers"`
	Source      string   `json:"source"`
}

// DNSResolver reads the node host's resolver nameservers.
func (n *NodeClient) DNSResolver(ctx context.Context) (*DNSResolverResp, error) {
	var out DNSResolverResp
	if err := n.getJSON(ctx, "/api/v1/local/dns-resolver", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Stats fetches the node's local container stats.
func (n *NodeClient) Stats(ctx context.Context) (NodeStats, error) {
	var out NodeStats
	if err := n.getJSON(ctx, "/api/v1/local/stats", &out); err != nil {
		return NodeStats{}, err
	}
	return out, nil
}

// HostStats fetches only the node's host-level CPU/mem + container count (the
// lightweight path — no per-container breakdown). Used by the streaming
// node-card path where the full LocalStats would block on container-heavy nodes.
func (n *NodeClient) HostStats(ctx context.Context) (HostStats, error) {
	var out HostStats
	if err := n.getJSON(ctx, "/api/v1/local/host-stats", &out); err != nil {
		return HostStats{}, err
	}
	return out, nil
}

// Exec runs a command inside a container on the node.
func (n *NodeClient) Exec(ctx context.Context, container, service string, slot int, cmd []string) (ExecResult, error) {
	body := map[string]any{
		"container": container,
		"service":   service,
		"slot":      slot,
		"command":   cmd,
	}
	var out ExecResult
	if err := n.postJSON(ctx, "/api/v1/local/exec", body, &out); err != nil {
		return ExecResult{}, err
	}
	return out, nil
}

// Host runs a command on the node's host.
func (n *NodeClient) Host(ctx context.Context, command string) (HostResult, error) {
	var out HostResult
	if err := n.postJSON(ctx, "/api/v1/local/host", map[string]string{"command": command}, &out); err != nil {
		return HostResult{}, err
	}
	return out, nil
}

// Proxy forwards an arbitrary request to this node worker's HTTP API and
// returns the status code + body (used by non-leader managers to forward
// write operations to the leader).
func (n *NodeClient) Proxy(method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequest(method, n.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	n.withAuth(req)
	resp, err := n.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data, nil
}

// ---- http helpers ----

func (n *NodeClient) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.base+path, nil)
	if err != nil {
		return err
	}
	n.withAuth(req)
	resp, err := n.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("node api %s: %s", path, errBody(data))
	}
	return json.Unmarshal(data, out)
}

func (n *NodeClient) postJSON(ctx context.Context, path string, body any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	n.withAuth(req)
	resp, err := n.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("node api %s: %s", path, errBody(data))
	}
	return json.Unmarshal(data, out)
}

func errBody(data []byte) string {
	var m map[string]string
	if json.Unmarshal(data, &m) == nil && m["error"] != "" {
		return m["error"]
	}
	return string(data)
}

// postJSONPull is postJSON over the unbounded client (image pulls).
func (n *NodeClient) postJSONPull(ctx context.Context, path string, body any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	n.withAuth(req)
	resp, err := n.hcPull.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("node api %s: %s", path, errBody(data))
	}
	return json.Unmarshal(data, out)
}

// postJSONFlow is postJSON over hcFlow: no fixed client timeout, bounded by
// the caller's context (the manager's flow budget), since a transaction's
// total duration is steps × per-step timeout.
func (n *NodeClient) postJSONFlow(ctx context.Context, path string, body any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	n.withAuth(req)
	resp, err := n.hcFlow.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("node api %s: %s", path, errBody(data))
	}
	return json.Unmarshal(data, out)
}

func hasPort(addr string) bool {
	for i := 0; i < len(addr); i++ {
		if addr[i] == ':' {
			return true
		}
	}
	return false
}

func hasScheme(addr string) bool {
	return len(addr) > 7 && (addr[:7] == "http://" || addr[:8] == "https://")
}

// nodeAddrs returns the address of every swarm node (from docker node ls).
func (o *Orchestrator) nodeAddrs(ctx context.Context) (map[string]string, error) {
	nodes, err := o.cli.ListNodes(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := map[string]string{} // nodeID -> addr
	for _, n := range nodes {
		if n.Status.State == "ready" && n.Status.Addr != "" {
			out[n.ID] = n.Status.Addr
		}
	}
	return out, nil
}

// NodeAddrs exposes nodeID -> addr for all ready swarm nodes (used by the MCP
// layer for cross-node aggregation).
func (o *Orchestrator) NodeAddrs(ctx context.Context) (map[string]string, error) {
	return o.nodeAddrs(ctx)
}

// NodeClientByAddr builds a client for a node worker at the given address.
func (o *Orchestrator) NodeClientByAddr(addr string) *NodeClient {
	return NewNodeClient(addr, o.authToken, o.nodePort())
}

// SelfNodeID returns this daemon's swarm node ID.
func (o *Orchestrator) SelfNodeID(ctx context.Context) (string, error) {
	n, err := o.cli.SelfNode(ctx)
	if err != nil {
		return "", err
	}
	return n.ID, nil
}

// nodeClientFor finds the node worker client for a task (by its node ID).
func (o *Orchestrator) nodeClientForTask(ctx context.Context, task docker.Task) (*NodeClient, error) {
	if task.NodeID == "" {
		return nil, fmt.Errorf("task %s has no node assignment", task.ID)
	}
	addrs, err := o.nodeAddrs(ctx)
	if err != nil {
		return nil, err
	}
	addr, ok := addrs[task.NodeID]
	if !ok {
		return nil, fmt.Errorf("no address for node %s", task.NodeID)
	}
	return NewNodeClient(addr, o.authToken, o.nodePort()), nil
}

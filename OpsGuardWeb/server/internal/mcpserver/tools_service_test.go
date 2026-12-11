// service_* 工具的端到端测试：真实 MCP 端点（go-sdk 客户端走 鉴权 → initialize →
// tools/call）+ mock Worker gRPC 服务。输出 schema 由 go-sdk 按输出结构体生成并在
// 服务端校验，所以必须经真实端点调用才能暴露「结构体与 schema 不符」这类问题；
// 断言因此都落在端点返回的 JSON 和落库的快照上，不依赖服务端的 Go 类型。
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"gopkg.in/yaml.v3"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/alertrule"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/cluster"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
	pb "gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/workerproxy/pb"
)

// fakeServiceWorker 是 service_* 工具测试用的 mock Worker：GetService 回可配置的
// 线上 spec 反解文本，Update 记录收到的配置体，ListAudit 回审计 JSON。
type fakeServiceWorker struct {
	pb.UnimplementedManagementServiceServer

	mu      sync.Mutex
	config  string   // GetService 回的反解配置（config_yaml）
	updates []string // Update 收到的配置体，按先后
	audit   []byte   // ListAudit 回的审计 JSON（Worker audit.Entry 的序列化形态）
}

func (f *fakeServiceWorker) GetService(_ context.Context, req *pb.GetServiceRequest) (*pb.ServiceDetail, error) {
	svcJSON, _ := json.Marshal(map[string]any{
		"ID": "s1",
		"Spec": map[string]any{
			"Name":         req.GetName(),
			"TaskTemplate": map[string]any{"ContainerSpec": map[string]any{"Image": "nginx:alpine"}},
			"Mode":         map[string]any{"Replicated": map[string]any{"Replicas": 2}},
		},
	})
	return &pb.ServiceDetail{
		ServiceJson: svcJSON, TasksJson: []byte("[]"),
		Running: 2, Desired: 2, Healthy: 2, ConfigYaml: f.config,
	}, nil
}

func (f *fakeServiceWorker) Update(_ context.Context, req *pb.UpdateRequest) (*pb.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, string(req.GetConfigBody()))
	return &pb.Operation{Id: "op1", Type: "update", Service: req.GetName(), Status: "pending"}, nil
}

func (f *fakeServiceWorker) ListAudit(context.Context, *pb.ListAuditRequest) (*pb.ListAuditResponse, error) {
	return &pb.ListAuditResponse{EntriesJson: f.audit}, nil
}

func (f *fakeServiceWorker) pushed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.updates...)
}

// startServiceMCP 起真实 MCP 端点（write 档 token）+ 集群 dev 指向 mock Worker，
// 返回已连接的会话与底层 store。cleanup 注册到 t.Cleanup。
func startServiceMCP(t *testing.T, w *fakeServiceWorker) (*mcp.ClientSession, *store.Store) {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "svc-tools-test"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	pb.RegisterManagementServiceServer(gs, w)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.GracefulStop)
	if err := st.PutCluster(&store.Cluster{Name: "dev", WorkerURL: "http://" + lis.Addr().String(), Status: store.ClusterOnline}); err != nil {
		t.Fatalf("put cluster: %v", err)
	}

	secret := "service-tools-secret"
	cs := cluster.New(st)
	h := New(Deps{
		Store:      st,
		Clusters:   cs,
		AlertRules: alertrule.New(st, cs),
		Config:     Config{Enabled: true, Tokens: []TokenConfig{{Name: "svc-test", Secret: secret, Scope: "write"}}},
		Log:        testLogger(),
	})
	srv := httptest.NewServer(middlewareAdapt(h.Middleware(), h.HTTPHandler()))
	t.Cleanup(srv.Close)

	cli := mcp.NewClient(&mcp.Implementation{Name: "service-tools-test", Version: "0"}, nil)
	tr := &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: &authTransport{base: http.DefaultTransport, secret: secret}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	session, err := cli.Connect(ctx, tr, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, st
}

// callTool 经真实端点调用工具，返回结构化输出；工具报错（含服务端输出校验失败）
// 归一为 error。
func callTool(t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, args map[string]any) (json.RawMessage, error) {
	t.Helper()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, err
	}
	if res.IsError {
		var msg []string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				msg = append(msg, tc.Text)
			}
		}
		return nil, fmt.Errorf("%s returned an error result: %s", name, strings.Join(msg, "; "))
	}
	if res.StructuredContent == nil {
		return nil, fmt.Errorf("%s returned no structured content", name)
	}
	return json.Marshal(res.StructuredContent)
}

// auditItems 把 service_audit 的输出解成记录数组。
func auditItems(t *testing.T, raw json.RawMessage) []map[string]any {
	t.Helper()
	var out struct {
		Items json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode output %s: %v", raw, err)
	}
	var items []map[string]any
	if err := json.Unmarshal(out.Items, &items); err != nil {
		t.Fatalf("items is not an array of objects (%s): %v", out.Items, err)
	}
	return items
}

// TestServiceAuditReturnsEntries service_audit 的输出必须是对象数组：输出结构体
// 原先用 json.RawMessage，go-sdk 把它生成为整数数组 schema，真实记录（对象数组）
// 过不了服务端校验，工具整体不可用。
func TestServiceAuditReturnsEntries(t *testing.T) {
	w := &fakeServiceWorker{audit: []byte(`[
		{"seq":12,"id":"ab12","ts":"2026-11-28T10:00:00Z","actor":"zcode","action":"update","service":"web","ok":true,"detail":"submitted; image=nginx:alpine"},
		{"seq":11,"id":"cd34","ts":"2026-11-28T09:00:00Z","actor":"console","action":"exec_in_container","service":"web","target":"node-1/abc123","command":"curl localhost","ok":false,"detail":"exit code 7"}
	]`)}
	session, _ := startServiceMCP(t, w)

	raw, err := callTool(t, context.Background(), session, "service_audit", map[string]any{"cluster": "dev"})
	if err != nil {
		t.Fatalf("service_audit: %v", err)
	}
	items := auditItems(t, raw)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2: %s", len(items), raw)
	}
	want := []map[string]any{
		{"seq": float64(12), "id": "ab12", "ts": "2026-11-28T10:00:00Z", "actor": "zcode", "action": "update",
			"service": "web", "ok": true, "detail": "submitted; image=nginx:alpine"},
		{"seq": float64(11), "id": "cd34", "ts": "2026-11-28T09:00:00Z", "actor": "console", "action": "exec_in_container",
			"service": "web", "target": "node-1/abc123", "command": "curl localhost", "ok": false, "detail": "exit code 7"},
	}
	for i := range want {
		a, _ := json.Marshal(items[i])
		b, _ := json.Marshal(want[i])
		if string(a) != string(b) {
			t.Errorf("entry %d = %s, want %s", i, a, b)
		}
	}
}

// TestServiceAuditEmpty Worker 无审计记录时 entries 序列化为 null：工具必须返回
// 空数组而非 null（数组 schema 不接受 null）。
func TestServiceAuditEmpty(t *testing.T) {
	for name, body := range map[string]string{"null": `null`, "empty array": `[]`} {
		session, _ := startServiceMCP(t, &fakeServiceWorker{audit: []byte(body)})
		raw, err := callTool(t, context.Background(), session, "service_audit", map[string]any{"cluster": "dev"})
		if err != nil {
			t.Fatalf("%s: service_audit: %v", name, err)
		}
		if items := auditItems(t, raw); len(items) != 0 {
			t.Fatalf("%s: items = %d, want none: %s", name, len(items), raw)
		}
	}
}

// TestServiceAuditCapsSize 结果体积防线：总量超限时丢弃最旧的整条记录，保留的
// 每条都完整（按字节硬截会切坏 JSON）。
func TestServiceAuditCapsSize(t *testing.T) {
	// 与 Worker 的返回顺序一致：最新（seq 最大）在前
	var entries []map[string]any
	for seq := 40; seq >= 1; seq-- {
		entries = append(entries, map[string]any{
			"seq": seq, "id": fmt.Sprintf("id%02d", seq), "ts": "2026-11-28T10:00:00Z", "actor": "zcode",
			"action": "exec_host_command", "detail": strings.Repeat("x", 8000),
		})
	}
	audit, _ := json.Marshal(entries)

	session, _ := startServiceMCP(t, &fakeServiceWorker{audit: audit})
	raw, err := callTool(t, context.Background(), session, "service_audit", map[string]any{"cluster": "dev", "limit": 100})
	if err != nil {
		t.Fatalf("service_audit: %v", err)
	}
	if len(raw) > maxResultBytes {
		t.Fatalf("output = %d bytes, over the %d-byte cap", len(raw), maxResultBytes)
	}
	items := auditItems(t, raw)
	if len(items) == 0 || len(items) >= len(entries) {
		t.Fatalf("items = %d, want a non-empty strict subset of %d", len(items), len(entries))
	}
	// 保留的是最新的一头：第一条仍是 seq 40
	if first, _ := items[0]["seq"].(float64); first != 40 {
		t.Fatalf("first kept entry has seq %.0f, want 40 (the newest must survive)", first)
	}
	prev := float64(41)
	for i, it := range items {
		d, _ := it["detail"].(string)
		if len(d) != 8000 {
			t.Fatalf("item %d detail truncated to %d bytes", i, len(d))
		}
		seq, _ := it["seq"].(float64)
		if seq >= prev {
			t.Fatalf("newest-first order broken at %d: seq %.0f then %.0f", i, prev, seq)
		}
		prev = seq
	}
}

// adoptLiveConfig 是 mock Worker 反解出的线上配置：以 `monitoring: {}` 结尾
// （swarm spec 不承载监控）。
const adoptLiveConfig = `service:
    name: web
    image: nginx:alpine
    env:
        - A=2
    mode: replicated
    replicas: 2
    imagePullPolicy: missing
monitoring: {}
`

// snapshotWithMonitoring 是带监控块的配置快照：monitoring 只存在于配置库。
const snapshotWithMonitoring = "service:\n  name: web\n  image: nginx:alpine\n  env:\n    - A=1\n" +
	"monitoring:\n  enabled: true\n  portChecks:\n    - port: \"8080\"\n"

// snapshotOf 读取服务配置快照并解析成通用映射。
func snapshotOf(t *testing.T, st *store.Store, service string) map[string]any {
	t.Helper()
	sc, err := st.GetServiceConfig("dev", service)
	if err != nil || sc == nil {
		t.Fatalf("snapshot %s: %v %+v", service, err, sc)
	}
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(sc.Config), &cfg); err != nil {
		t.Fatalf("parse snapshot:\n%s\n%v", sc.Config, err)
	}
	return cfg
}

// wantKeptMonitoring 是 snapshotWithMonitoring 的监控块解析后的形态。
func wantKeptMonitoring() map[string]any {
	var cfg map[string]any
	_ = yaml.Unmarshal([]byte(snapshotWithMonitoring), &cfg)
	return cfg["monitoring"].(map[string]any)
}

// TestServiceAdoptKeepsSnapshotMonitoring 收编把快照的 service 块换成线上反解
// 结果，monitoring 块保留——反解结果里没有它，整份覆盖就把监控声明抹掉了。
// 收编不下发任何更新。
func TestServiceAdoptKeepsSnapshotMonitoring(t *testing.T) {
	w := &fakeServiceWorker{config: adoptLiveConfig}
	session, st := startServiceMCP(t, w)
	if err := st.PutServiceConfig("dev", "web", snapshotWithMonitoring); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}

	raw, err := callTool(t, context.Background(), session, "service_adopt", map[string]any{"cluster": "dev", "service": "web"})
	if err != nil {
		t.Fatalf("service_adopt: %v", err)
	}
	var out struct {
		Cluster  string `json:"cluster"`
		Service  string `json:"service"`
		Adopted  bool   `json:"adopted"`
		Previous string `json:"previous_snapshot_time"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode output %s: %v", raw, err)
	}
	if !out.Adopted || out.Cluster != "dev" || out.Service != "web" {
		t.Fatalf("output = %s", raw)
	}
	if prev, perr := time.Parse(time.RFC3339, out.Previous); perr != nil || prev.IsZero() {
		t.Errorf("previous_snapshot_time = %q, want the overwritten snapshot's time", out.Previous)
	}

	snap := snapshotOf(t, st, "web")
	svc, _ := snap["service"].(map[string]any)
	if env, ok := svc["env"].([]any); !ok || len(env) != 1 || env[0] != "A=2" {
		t.Errorf("snapshot service block was not replaced by the live one: %v", svc)
	}
	if mon, _ := snap["monitoring"].(map[string]any); !reflect.DeepEqual(mon, wantKeptMonitoring()) {
		t.Errorf("adopt wiped the snapshot's monitoring block: %v", mon)
	}
	if pushed := w.pushed(); len(pushed) != 0 {
		t.Errorf("adopt must not push updates to the worker, got %d", len(pushed))
	}
}

// TestServiceAdoptWithoutSnapshot 此前无快照的服务：反解配置原样落盘，
// previous_snapshot_time 为空。
func TestServiceAdoptWithoutSnapshot(t *testing.T) {
	w := &fakeServiceWorker{config: adoptLiveConfig}
	session, st := startServiceMCP(t, w)

	raw, err := callTool(t, context.Background(), session, "service_adopt", map[string]any{"cluster": "dev", "service": "web2"})
	if err != nil {
		t.Fatalf("service_adopt: %v", err)
	}
	var out struct {
		Previous string `json:"previous_snapshot_time"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode output %s: %v", raw, err)
	}
	if out.Previous != "" {
		t.Errorf("previous_snapshot_time = %q, want empty (no previous snapshot)", out.Previous)
	}
	sc, err := st.GetServiceConfig("dev", "web2")
	if err != nil || sc == nil || sc.Config != adoptLiveConfig {
		t.Fatalf("snapshot = %+v, err %v; want the reverse-translated text as is", sc, err)
	}
}

// TestServiceUpdateKeepsSnapshotMonitoring service_update 提交的配置没带监控
// （控制台编辑预填就是这副样子，Worker 对它不改动已注册的监控）：配置原样下发，
// 快照保留原监控块——否则 service_get 之后就再也看不到它了。
func TestServiceUpdateKeepsSnapshotMonitoring(t *testing.T) {
	w := &fakeServiceWorker{}
	session, st := startServiceMCP(t, w)
	if err := st.PutServiceConfig("dev", "web", snapshotWithMonitoring); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	submitted := "service:\n  name: web\n  image: nginx:alpine\n  env:\n    - A=2\nmonitoring: {}\n"

	if _, err := callTool(t, context.Background(), session, "service_update", map[string]any{
		"cluster": "dev", "service": "web", "config": submitted,
	}); err != nil {
		t.Fatalf("service_update: %v", err)
	}
	if pushed := w.pushed(); len(pushed) != 1 || pushed[0] != submitted {
		t.Fatalf("worker must receive the submitted config verbatim, got %q", pushed)
	}
	snap := snapshotOf(t, st, "web")
	if svc, _ := snap["service"].(map[string]any); !reflect.DeepEqual(svc["env"], []any{"A=2"}) {
		t.Errorf("snapshot service block not updated: %v", svc)
	}
	if mon, _ := snap["monitoring"].(map[string]any); !reflect.DeepEqual(mon, wantKeptMonitoring()) {
		t.Errorf("update wiped the snapshot's monitoring block: %v", mon)
	}
}

// TestServiceUpdateWithOwnMonitoringWins service_update 自己带了监控块（改了
// 端口）：快照以提交的为准。
func TestServiceUpdateWithOwnMonitoringWins(t *testing.T) {
	w := &fakeServiceWorker{}
	session, st := startServiceMCP(t, w)
	if err := st.PutServiceConfig("dev", "web", snapshotWithMonitoring); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	submitted := "service:\n  name: web\n  image: nginx:alpine\nmonitoring:\n  enabled: true\n  portChecks:\n    - port: \"9090\"\n"

	if _, err := callTool(t, context.Background(), session, "service_update", map[string]any{
		"cluster": "dev", "service": "web", "config": submitted,
	}); err != nil {
		t.Fatalf("service_update: %v", err)
	}
	sc, _ := st.GetServiceConfig("dev", "web")
	if sc == nil || sc.Config != submitted {
		t.Fatalf("snapshot = %q, want the submitted config as is", sc.Config)
	}
}

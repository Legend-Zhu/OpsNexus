package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc"
	"gopkg.in/yaml.v3"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/alertrule"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/cluster"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
	pb "gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/workerproxy/pb"
)

// liveReverse 是 mock Worker 反解出的线上配置：以 `monitoring: {}` 结尾
// （swarm spec 不承载监控）。
const liveReverse = `service:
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

// workloadWorker 是工作负载 handler 测试用的 mock Worker：GetService 回可配置的
// 反解配置，Update 记录收到的配置体。
type workloadWorker struct {
	pb.UnimplementedManagementServiceServer
	config  atomic.Pointer[string] // nil = Worker 反解失败
	mu      sync.Mutex
	updates []string
}

func (m *workloadWorker) GetService(_ context.Context, req *pb.GetServiceRequest) (*pb.ServiceDetail, error) {
	svcJSON, _ := json.Marshal(map[string]any{
		"ID": "s1",
		"Spec": map[string]any{
			"Name":         req.GetName(),
			"TaskTemplate": map[string]any{"ContainerSpec": map[string]any{"Image": "nginx:alpine"}},
			"Mode":         map[string]any{"Replicated": map[string]any{"Replicas": 2}},
		},
	})
	cfg := ""
	if p := m.config.Load(); p != nil {
		cfg = *p
	}
	return &pb.ServiceDetail{
		ServiceJson: svcJSON, TasksJson: []byte("[]"),
		Running: 2, Desired: 2, Healthy: 2, ConfigYaml: cfg,
	}, nil
}

func (m *workloadWorker) Update(_ context.Context, req *pb.UpdateRequest) (*pb.Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updates = append(m.updates, string(req.GetConfigBody()))
	return &pb.Operation{Id: "op1", Type: "update", Service: req.GetName(), Status: "pending"}, nil
}

func (m *workloadWorker) pushed() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.updates...)
}

// newWorkloadHandlers 起带 mock Worker 的 Handlers（集群 dev），返回可播种的 store。
func newWorkloadHandlers(t *testing.T) (*Handlers, *store.Store, *workloadWorker) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	st, err := store.Open(filepath.Join(t.TempDir(), "ogw-workload-test"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	w := &workloadWorker{}
	cfg := liveReverse
	w.config.Store(&cfg)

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
	cs := cluster.New(st)
	return &Handlers{clusters: cs, ruleSvc: alertrule.New(st, cs)}, st, w
}

// prefillFromGet 调 GET 工作负载详情，返回响应里的编辑预填文本。
func prefillFromGet(t *testing.T, h *Handlers) string {
	t.Helper()
	code, body := callHandler(t, h.GetWorkload, http.MethodGet, "")
	if code != http.StatusOK {
		t.Fatalf("get workload = %d %s", code, body)
	}
	var resp struct {
		Data struct {
			Config string `json:"config"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode response %s: %v", body, err)
	}
	return resp.Data.Config
}

// TestGetWorkloadPrefillShowsMonitoring 编辑弹窗的预填：service 块来自线上 spec
// 的反解，monitoring 块取配置库里生效的那个——配置快照优先，快照没带则取告警
// 规则，都没有才留空块。此前预填原样是反解结果（`monitoring: {}`），服务明明配了
// 监控，弹窗里却看不到。
func TestGetWorkloadPrefillShowsMonitoring(t *testing.T) {
	const storedMonitoring = "monitoring:\n  enabled: true\n  portChecks:\n    - port: \"8080\"\n"
	rule := &store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		Enabled:    true,
		HTTPChecks: []store.HTTPCheck{{URL: "http://localhost:8080/health"}},
	}}
	wantRuleBlock := map[string]any{"enabled": true, "httpChecks": []any{map[string]any{"url": "http://localhost:8080/health"}}}
	wantStoredBlock := func(t *testing.T) map[string]any {
		t.Helper()
		return parseSnapshotText(t, storedMonitoring)["monitoring"].(map[string]any)
	}
	wantLiveService := func(t *testing.T) map[string]any {
		t.Helper()
		return parseSnapshotText(t, liveReverse)["service"].(map[string]any)
	}

	t.Run("snapshot monitoring is shown", func(t *testing.T) {
		h, st, _ := newWorkloadHandlers(t)
		if err := st.PutServiceConfig("dev", "web", "service:\n  name: web\n  image: nginx:alpine\n  env:\n    - A=1\n"+storedMonitoring); err != nil {
			t.Fatalf("seed snapshot: %v", err)
		}
		got := parseSnapshotText(t, prefillFromGet(t, h))
		if !reflect.DeepEqual(got["service"], wantLiveService(t)) {
			t.Errorf("service block must still be the live reverse translation:\n%v", got["service"])
		}
		if !reflect.DeepEqual(got["monitoring"], wantStoredBlock(t)) {
			t.Errorf("snapshot monitoring not shown in the prefill: %v", got["monitoring"])
		}
	})
	t.Run("alert rule is used when the snapshot carries no monitoring", func(t *testing.T) {
		h, st, _ := newWorkloadHandlers(t)
		if err := st.PutServiceConfig("dev", "web", "service:\n  name: web\n  image: nginx:alpine\n  env:\n    - A=1\n"); err != nil {
			t.Fatalf("seed snapshot: %v", err)
		}
		if err := st.PutAlertRule(rule); err != nil {
			t.Fatalf("seed rule: %v", err)
		}
		got := parseSnapshotText(t, prefillFromGet(t, h))
		if !reflect.DeepEqual(got["service"], wantLiveService(t)) {
			t.Errorf("service block must still be the live reverse translation:\n%v", got["service"])
		}
		if !reflect.DeepEqual(got["monitoring"], wantRuleBlock) {
			t.Errorf("alert rule monitoring not shown in the prefill: %v", got["monitoring"])
		}
	})
	t.Run("no snapshot at all: alert rule still fills the block", func(t *testing.T) {
		h, st, _ := newWorkloadHandlers(t)
		if err := st.PutAlertRule(rule); err != nil {
			t.Fatalf("seed rule: %v", err)
		}
		got := parseSnapshotText(t, prefillFromGet(t, h))
		if !reflect.DeepEqual(got["monitoring"], wantRuleBlock) {
			t.Errorf("alert rule monitoring not shown in the prefill: %v", got["monitoring"])
		}
	})
	t.Run("snapshot monitoring wins over a stale rule", func(t *testing.T) {
		h, st, _ := newWorkloadHandlers(t)
		if err := st.PutServiceConfig("dev", "web", "service:\n  name: web\n  image: nginx:alpine\n"+storedMonitoring); err != nil {
			t.Fatalf("seed snapshot: %v", err)
		}
		if err := st.PutAlertRule(rule); err != nil {
			t.Fatalf("seed rule: %v", err)
		}
		got := parseSnapshotText(t, prefillFromGet(t, h))
		if !reflect.DeepEqual(got["monitoring"], wantStoredBlock(t)) {
			t.Errorf("the snapshot's monitoring must win over the rule: %v", got["monitoring"])
		}
	})
	t.Run("nothing configured leaves the empty block", func(t *testing.T) {
		h, _, _ := newWorkloadHandlers(t)
		if got := prefillFromGet(t, h); got != liveReverse {
			t.Errorf("prefill must be handed back unchanged, got:\n%s", got)
		}
	})
	t.Run("reverse translation unavailable: the snapshot text is used as is", func(t *testing.T) {
		h, st, w := newWorkloadHandlers(t)
		w.config.Store(nil)
		snapshot := "# 部署时的原文\nservice:\n  name: web\n  image: nginx:alpine\n" + storedMonitoring
		if err := st.PutServiceConfig("dev", "web", snapshot); err != nil {
			t.Fatalf("seed snapshot: %v", err)
		}
		if got := prefillFromGet(t, h); got != snapshot {
			t.Errorf("prefill must be the snapshot verbatim, got:\n%s", got)
		}
	})
}

// parseSnapshotText 把 YAML 配置文本解析成通用映射（经 JSON 往返得到可 DeepEqual 的形态）。
func parseSnapshotText(t *testing.T, text string) map[string]any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("parse config: %v\n%s", err, text)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("config root is not a mapping: %v", err)
	}
	return cfg
}

// callHandler 以路径参数 dev/web 调用 handler，返回响应码与响应体。
func callHandler(t *testing.T, handler gin.HandlerFunc, method, body string) (int, []byte) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, "/", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "name", Value: "dev"}, {Key: "service", Value: "web"}}
	handler(c)
	return w.Code, w.Body.Bytes()
}

// snapshotOf 解析 web 的配置快照。
func snapshotOf(t *testing.T, st *store.Store) map[string]any {
	t.Helper()
	sc, err := st.GetServiceConfig("dev", "web")
	if err != nil || sc == nil {
		t.Fatalf("snapshot: %v %+v", err, sc)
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

// TestAdoptWorkloadKeepsSnapshotMonitoring 控制台「一键收编」：快照的 service
// 块换成线上反解结果，monitoring 块保留。
func TestAdoptWorkloadKeepsSnapshotMonitoring(t *testing.T) {
	h, st, _ := newWorkloadHandlers(t)
	if err := st.PutServiceConfig("dev", "web", snapshotWithMonitoring); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	code, body := callHandler(t, h.AdoptWorkload, http.MethodPost, "")
	if code != http.StatusOK {
		t.Fatalf("adopt = %d %s", code, body)
	}
	snap := snapshotOf(t, st)
	if svc, _ := snap["service"].(map[string]any); !reflect.DeepEqual(svc["env"], []any{"A=2"}) {
		t.Errorf("snapshot service block was not replaced by the live one: %v", svc)
	}
	if mon, _ := snap["monitoring"].(map[string]any); !reflect.DeepEqual(mon, wantKeptMonitoring()) {
		t.Errorf("adopt wiped the snapshot's monitoring block: %v", mon)
	}
}

// TestAdoptWorkloadWithoutReverseConfig Worker 反解失败 → 409，快照不动。
func TestAdoptWorkloadWithoutReverseConfig(t *testing.T) {
	h, st, w := newWorkloadHandlers(t)
	w.config.Store(nil)
	if err := st.PutServiceConfig("dev", "web", snapshotWithMonitoring); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	code, _ := callHandler(t, h.AdoptWorkload, http.MethodPost, "")
	if code != http.StatusConflict {
		t.Fatalf("adopt without a reverse-translated spec = %d, want 409", code)
	}
	if sc, _ := st.GetServiceConfig("dev", "web"); sc == nil || sc.Config != snapshotWithMonitoring {
		t.Fatalf("snapshot must be left alone on a refused adopt, got %+v", sc)
	}
}

// TestUpdateWorkloadKeepsSnapshotMonitoring 控制台编辑保存：提交的配置是反解预填
// 加改动，不带监控——快照保留原监控块。
func TestUpdateWorkloadKeepsSnapshotMonitoring(t *testing.T) {
	h, st, w := newWorkloadHandlers(t)
	if err := st.PutServiceConfig("dev", "web", snapshotWithMonitoring); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	submitted := "service:\n  name: web\n  image: nginx:alpine\n  env:\n    - A=2\nmonitoring: {}\n"
	req, _ := json.Marshal(map[string]string{"config": submitted})
	code, body := callHandler(t, h.UpdateWorkload, http.MethodPut, string(req))
	if code != http.StatusAccepted {
		t.Fatalf("update = %d %s", code, body)
	}
	if pushed := w.pushed(); len(pushed) != 1 || pushed[0] != submitted {
		t.Fatalf("worker must receive the submitted config verbatim, got %q", pushed)
	}
	snap := snapshotOf(t, st)
	if svc, _ := snap["service"].(map[string]any); !reflect.DeepEqual(svc["env"], []any{"A=2"}) {
		t.Errorf("snapshot service block not updated: %v", svc)
	}
	if mon, _ := snap["monitoring"].(map[string]any); !reflect.DeepEqual(mon, wantKeptMonitoring()) {
		t.Errorf("update wiped the snapshot's monitoring block: %v", mon)
	}
}

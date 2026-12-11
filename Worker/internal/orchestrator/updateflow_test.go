package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// fakeUpdateDocker drives the Update one-flow tests: GetService answers with
// the live service, ServiceUpdate/ImagePull record calls in a shared event
// timeline so pull-before-switch ordering is assertable.
type fakeUpdateDocker struct {
	docker.Client
	live   docker.Service
	nodes  []docker.Node
	selfID string
	tasks  []docker.Task

	mu     sync.Mutex
	events []string // "pull:<ref>" (local engine) | "update"
}

func (f *fakeUpdateDocker) ListNetworks(context.Context) ([]docker.Network, error) { return nil, nil }

func (f *fakeUpdateDocker) InspectNetwork(_ context.Context, id string) (docker.Network, error) {
	return docker.Network{}, fmt.Errorf("network %s not found", id)
}

func (f *fakeUpdateDocker) Info(context.Context) (docker.Info, error) {
	return docker.Info{Swarm: docker.SwarmInfo{ControlAvailable: true}}, nil
}

func (f *fakeUpdateDocker) GetService(_ context.Context, _ string) (docker.Service, error) {
	return f.live, nil
}

func (f *fakeUpdateDocker) ListNodes(context.Context, docker.Filter) ([]docker.Node, error) {
	return f.nodes, nil
}

func (f *fakeUpdateDocker) SelfNode(context.Context) (docker.Node, error) {
	for _, n := range f.nodes {
		if n.ID == f.selfID {
			return n, nil
		}
	}
	return docker.Node{ID: f.selfID}, nil
}

func (f *fakeUpdateDocker) ServiceTasks(context.Context, string) ([]docker.Task, error) {
	return f.tasks, nil
}

func (f *fakeUpdateDocker) ImagePull(_ context.Context, ref, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "pull:"+ref)
	return nil
}

func (f *fakeUpdateDocker) ServiceUpdate(_ context.Context, _ string, spec docker.ServiceSpec, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "update:"+spec.TaskTemplate.ContainerSpec.Image)
	return nil
}

// events snapshot helper.
func (f *fakeUpdateDocker) snapshotEvents() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.events))
	copy(out, f.events)
	return out
}

// pullServer accepts or rejects node pulls per failPulls.
func pullServer(t *testing.T, failPulls bool, hits *int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/local/images/pull" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Image string `json:"image"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		*hits++
		if failPulls {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		_, _ = w.Write([]byte(`{"node":"fake","image":"` + req.Image + `","ok":true}`))
	}))
}

// TestUpdateNoOpSkipsServiceUpdate: 配置与线上 spec 等价（未改内容保存）→
// 不触碰服务，操作直接 done。
func TestUpdateNoOpSkipsServiceUpdate(t *testing.T) {
	cfg := richServiceConfig("web", "app:1")
	cfg.ApplyDefaults()
	liveSpec, err := Translate(cfg)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	fake := &fakeUpdateDocker{live: docker.Service{ID: "svc1", Spec: liveSpec}, selfID: "n1"}
	o := New(fake, NewOperationStore(10), nil)

	op, err := o.Update(context.Background(), "web", cfg)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if op.Status != OpStatusDone {
		t.Fatalf("status = %q, want done", op.Status)
	}
	if !strings.Contains(strings.Join(op.Steps, "\n"), "nothing to update") {
		t.Errorf("steps missing no-op marker: %v", op.Steps)
	}
	if evts := fake.snapshotEvents(); len(evts) != 0 {
		t.Errorf("service touched on no-op save: %v", evts)
	}
}

// TestUpdateImageChangePrePullsThenSwitches: 镜像变更 → 先在运行副本节点全量
// 预拉（本机走本地引擎、远端走 node API），拉完才切换。
func TestUpdateImageChangePrePullsThenSwitches(t *testing.T) {
	var hits int64
	srv := pullServer(t, false, &hits)
	defer srv.Close()
	remoteAddr := strings.TrimPrefix(srv.URL, "http://")

	fake := &fakeUpdateDocker{
		live:   docker.Service{ID: "svc1", Spec: docker.ServiceSpec{Name: "web", TaskTemplate: docker.TaskSpec{ContainerSpec: docker.ContainerSpec{Image: "app:1"}}}},
		nodes:  []docker.Node{newNode("n1", "manager-1", "ready", "10.0.0.1"), newNode("n2", "worker-1", "ready", remoteAddr)},
		selfID: "n1",
		tasks: []docker.Task{
			{ID: "t1", NodeID: "n1", DesiredState: "running", Status: docker.TaskStatus{State: "running"}},
			{ID: "t2", NodeID: "n2", DesiredState: "running", Status: docker.TaskStatus{State: "running"}},
		},
	}
	o := New(fake, NewOperationStore(10), nil)

	cfg := &config.Config{Service: config.Service{Name: "web", Image: "app:2"}}
	cfg.ApplyDefaults()
	op, err := o.Update(context.Background(), "web", cfg)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	final := waitForTerminalOp(t, o, op.ID)
	if final.Status != OpStatusHealthy {
		t.Fatalf("status = %q (err=%q, steps=%v)", final.Status, final.Error, final.Steps)
	}
	if atomicHits := hits; atomicHits != 1 {
		t.Errorf("remote pulls = %d, want 1", atomicHits)
	}
	events := fake.snapshotEvents()
	pullIdx, updateIdx := -1, -1
	for i, e := range events {
		switch {
		case strings.HasPrefix(e, "pull:app:2"):
			pullIdx = i
		case e == "update:app:2":
			updateIdx = i
		}
	}
	if pullIdx < 0 || updateIdx < 0 {
		t.Fatalf("missing events (want pull:app:2 then update:app:2): %v", events)
	}
	if pullIdx > updateIdx {
		t.Errorf("pull must precede update: %v", events)
	}
	if !strings.Contains(strings.Join(final.Steps, "\n"), "pre-pulling on 2 node(s)") {
		t.Errorf("steps missing pre-pull line: %v", final.Steps)
	}
}

// TestUpdatePrePullFailureAborts: 任一节点预拉失败 → 不切换，服务保持原样。
func TestUpdatePrePullFailureAborts(t *testing.T) {
	var hits int64
	srv := pullServer(t, true, &hits)
	defer srv.Close()
	remoteAddr := strings.TrimPrefix(srv.URL, "http://")

	fake := &fakeUpdateDocker{
		live:   docker.Service{ID: "svc1", Spec: docker.ServiceSpec{Name: "web", TaskTemplate: docker.TaskSpec{ContainerSpec: docker.ContainerSpec{Image: "app:1"}}}},
		nodes:  []docker.Node{newNode("n1", "manager-1", "ready", "10.0.0.1"), newNode("n2", "worker-1", "ready", remoteAddr)},
		selfID: "n1",
		tasks: []docker.Task{
			// 运行副本只在远端节点：预拉失败即中止
			{ID: "t2", NodeID: "n2", DesiredState: "running", Status: docker.TaskStatus{State: "running"}},
		},
	}
	o := New(fake, NewOperationStore(10), nil)

	cfg := &config.Config{Service: config.Service{Name: "web", Image: "app:2"}}
	cfg.ApplyDefaults()
	op, err := o.Update(context.Background(), "web", cfg)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	final := waitForTerminalOp(t, o, op.ID)
	if final.Status != OpStatusFailed {
		t.Fatalf("status = %q, want failed", final.Status)
	}
	if !strings.Contains(final.Error, "update aborted") {
		t.Errorf("error missing abort marker: %q", final.Error)
	}
	for _, e := range fake.snapshotEvents() {
		if strings.HasPrefix(e, "update:") {
			t.Errorf("service must not be touched after pre-pull failure: %v", fake.snapshotEvents())
			break
		}
	}
	if hits == 0 {
		t.Error("remote pull never attempted")
	}
}

// TestUpdateMonitoringBlockAlwaysFlows: 仅监控块变化（spec 等价）不得被 no-op
// 吞掉——监控必须应用并落盘（告警规则级联停用路径依赖此行为）；同时服务块与
// 线上等价，引擎不写：反解出的 spec 对契约外字段有损，等价配置不得回写引擎。
func TestUpdateMonitoringBlockAlwaysFlows(t *testing.T) {
	cfgBase := &config.Config{Service: config.Service{Name: "web", Image: "app:1"}}
	cfgBase.ApplyDefaults()
	liveSpec, _ := Translate(cfgBase)
	fake := &fakeUpdateDocker{live: docker.Service{ID: "svc1", Spec: liveSpec}, selfID: "n1"}
	reg := &probeRegistrar{}
	monCfg := NewMonitorConfigStore(filepath.Join(t.TempDir(), "monitoring.json"))
	o := New(fake, NewOperationStore(10), nil)
	o.SetMonitor(reg)
	o.SetMonitorConfigStore(monCfg)

	cfg := &config.Config{
		Service: config.Service{Name: "web", Image: "app:1"},
		// 与告警规则级联停用同形：enabled:false + 原检查项
		Monitoring: config.Monitoring{Enabled: false, PortChecks: []config.PortCheck{{Port: "8080"}}},
	}
	cfg.ApplyDefaults()
	op, err := o.Update(context.Background(), "web", cfg)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if op.Status != OpStatusDone {
		t.Fatalf("status = %q, want done: a monitoring-only update has nothing to wait for (steps %v)", op.Status, op.Steps)
	}
	if !strings.Contains(strings.Join(op.Steps, "\n"), "engine spec left untouched") {
		t.Errorf("steps missing the monitoring-only marker: %v", op.Steps)
	}
	if evts := fake.snapshotEvents(); len(evts) != 0 {
		t.Errorf("engine must not be written with an equivalent service config: %v", evts)
	}
	if _, running := reg.probes("web"); running {
		t.Error("disabled monitoring block was not applied")
	}
	all, err := monCfg.All()
	if err != nil {
		t.Fatalf("monitor configs: %v", err)
	}
	if m, ok := all["web"]; !ok || m.Enabled {
		t.Errorf("monitoring block not persisted as disabled: %+v", m)
	}
}

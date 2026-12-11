package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// probeRegistrar models the piece of monitor.Manager's Register contract the
// Update monitoring tests depend on: a disabled block stops the service's
// running jobs, only an enabled one (re)starts them.
type probeRegistrar struct {
	mu      sync.Mutex
	running map[string]config.Monitoring
	calls   int
}

func (r *probeRegistrar) Register(service string, mc *config.Monitoring) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.running == nil {
		r.running = map[string]config.Monitoring{}
	}
	if mc == nil || !mc.Enabled {
		delete(r.running, service)
		return
	}
	r.running[service] = *mc
}

func (r *probeRegistrar) Unregister(service string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.running, service)
}

func (*probeRegistrar) EmitEvent(string, string, string, string, string) {}

func (r *probeRegistrar) probes(service string) (config.Monitoring, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.running[service]
	return m, ok
}

// fakeMonDocker is fakeUpdateDocker that also answers ListServices, so
// RestoreMonitors (the Worker-restart stand-in) sees the live service.
type fakeMonDocker struct{ *fakeUpdateDocker }

func (f *fakeMonDocker) ListServices(context.Context, docker.Filter) ([]docker.Service, error) {
	return []docker.Service{f.live}, nil
}

// newMonitoringOrch 服务 web（app:1，env A=1）线上运行，带一条由告警规则注册的
// 端口探测（运行中 + 已落盘）。返回的 fake 记录 ServiceUpdate 调用。
func newMonitoringOrch(t *testing.T) (*Orchestrator, *fakeMonDocker, *probeRegistrar, *MonitorConfigStore) {
	t.Helper()
	base := &config.Config{Service: config.Service{Name: "web", Image: "app:1", Env: []string{"A=1"}}}
	base.ApplyDefaults()
	liveSpec, err := Translate(base)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	fake := &fakeMonDocker{fakeUpdateDocker: &fakeUpdateDocker{
		live:   docker.Service{ID: "svc1", Spec: liveSpec},
		selfID: "n1",
		tasks:  []docker.Task{{ID: "t1", NodeID: "n1", DesiredState: "running", Status: docker.TaskStatus{State: "running"}}},
	}}
	reg := &probeRegistrar{}
	monCfg := NewMonitorConfigStore(filepath.Join(t.TempDir(), "monitoring.json"))
	o := New(fake, NewOperationStore(10), nil)
	o.SetReadyTimeout(time.Second)
	o.SetMonitor(reg)
	o.SetMonitorConfigStore(monCfg)

	// 监控由别处注册（告警规则）：不经 Update，直接进注册器和持久化存储
	rule := config.Monitoring{Enabled: true, PortChecks: []config.PortCheck{{Port: "8080"}}}
	reg.Register("web", &rule)
	reg.calls = 0
	o.saveMonitoring("web", rule)
	return o, fake, reg, monCfg
}

// TestUpdateUnmentionedMonitoringKeepsProbes 控制台编辑保存：预填是线上 spec
// 的反解（以 `monitoring: {}` 结尾），只改了 service 块——未提及 monitoring，
// 不得停掉告警规则注册的探测，也不得改动已落盘的监控配置。
func TestUpdateUnmentionedMonitoringKeepsProbes(t *testing.T) {
	o, fake, reg, monCfg := newMonitoringOrch(t)
	ctx := context.Background()

	prefill, err := ReverseTranslateResolved(ctx, fake, fake.live)
	if err != nil {
		t.Fatalf("reverse translate: %v", err)
	}
	body, err := yaml.Marshal(prefill)
	if err != nil {
		t.Fatalf("marshal prefill: %v", err)
	}
	if !strings.HasSuffix(string(body), "monitoring: {}\n") {
		t.Fatalf("prefill must end with an empty monitoring block, got:\n%s", body)
	}
	// 用户只改了 env
	edited := strings.Replace(string(body), "- A=1", "- A=2", 1)
	if edited == string(body) {
		t.Fatalf("env entry not found in prefill:\n%s", body)
	}
	cfg, err := config.LoadBytes("deploy.yaml", []byte(edited))
	if err != nil {
		t.Fatalf("load edited config: %v", err)
	}
	if cfg.MonitoringMentioned() {
		t.Fatal("page edit must not mention monitoring")
	}

	op, err := o.Update(ctx, "web", cfg)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if final := waitForTerminalOp(t, o, op.ID); final.Status != OpStatusHealthy {
		t.Fatalf("status = %q (err=%q, steps=%v)", final.Status, final.Error, final.Steps)
	}
	// service 块的改动确实下发了
	if evts := fake.snapshotEvents(); len(evts) != 1 || evts[0] != "update:app:1" {
		t.Errorf("service update not applied once: %v", evts)
	}
	if m, ok := reg.probes("web"); !ok || !m.Enabled || len(m.PortChecks) != 1 {
		t.Errorf("probes registered elsewhere were stopped/changed: running=%v %+v", ok, m)
	}
	if reg.calls != 0 {
		t.Errorf("Update re-registered monitoring %d time(s); an unmentioned block must not reach the registrar", reg.calls)
	}
	all, err := monCfg.All()
	if err != nil {
		t.Fatalf("monitor configs: %v", err)
	}
	if m := all["web"]; !m.Enabled || len(m.PortChecks) != 1 || m.PortChecks[0].Port != "8080" {
		t.Errorf("persisted monitoring config was changed: %+v", m)
	}
}

// TestUpdateExplicitDisableStopsAndPersistsProbes 告警规则级联停用下发的是
// `enabled: false`（不带检查项），service 块与线上等价：必须流过 no-op 守卫，
// 停掉探测，并把禁用态落盘（否则 Worker 重启会把已删规则的探测复活）。
func TestUpdateExplicitDisableStopsAndPersistsProbes(t *testing.T) {
	o, fake, reg, monCfg := newMonitoringOrch(t)

	cfg, err := config.LoadBytes("deploy.yaml", []byte(
		"service:\n  name: web\n  image: app:1\n  env:\n    - A=1\nmonitoring:\n  enabled: false\n"))
	if err != nil {
		t.Fatalf("load disable config: %v", err)
	}
	if !cfg.MonitoringMentioned() {
		t.Fatal("an explicit `enabled` key must count as mentioned")
	}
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
		t.Errorf("stopping monitoring must not rewrite the service: %v", evts)
	}
	if _, running := reg.probes("web"); running {
		t.Error("probes keep running after an explicit disable")
	}
	all, err := monCfg.All()
	if err != nil {
		t.Fatalf("monitor configs: %v", err)
	}
	if m := all["web"]; m.Enabled || len(m.PortChecks) != 0 {
		t.Errorf("disabled state not persisted (restart would resurrect the probes): %+v", m)
	}
	// 重建（模拟 Worker 重启）：已禁用的监控不得恢复
	if restored, _, err := o.RestoreMonitors(context.Background()); err != nil || restored != 0 {
		t.Errorf("RestoreMonitors after disable = restored %d, err %v; want 0, nil", restored, err)
	}
	if _, running := reg.probes("web"); running {
		t.Error("probes resurrected by RestoreMonitors")
	}
}

// TestUpdateMonitoringOnlyApplyLeavesEngineAlone 告警规则下发的形态：线上配置
// 原样 + 规则的 monitoring 块（服务块与线上等价）。监控生效并落盘，引擎不写——
// 反解出的 spec 对契约外字段有损，等价的服务配置不得回写。
func TestUpdateMonitoringOnlyApplyLeavesEngineAlone(t *testing.T) {
	o, fake, reg, monCfg := newMonitoringOrch(t)

	// 下发的配置就是线上 spec 的反解文本，只换了 monitoring 块
	prefill, err := ReverseTranslateResolved(context.Background(), fake, fake.live)
	if err != nil {
		t.Fatalf("reverse translate: %v", err)
	}
	body, err := yaml.Marshal(prefill)
	if err != nil {
		t.Fatalf("marshal prefill: %v", err)
	}
	text := strings.Replace(string(body), "monitoring: {}\n",
		"monitoring:\n  enabled: true\n  httpChecks:\n    - url: http://localhost:8080/health\n", 1)
	cfg, err := config.LoadBytes("deploy.yaml", []byte(text))
	if err != nil {
		t.Fatalf("load rule config: %v", err)
	}

	op, err := o.Update(context.Background(), "web", cfg)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if op.Status != OpStatusDone {
		t.Fatalf("status = %q, want done (steps %v)", op.Status, op.Steps)
	}
	if evts := fake.snapshotEvents(); len(evts) != 0 {
		t.Errorf("applying a rule must not rewrite the service: %v", evts)
	}
	m, running := reg.probes("web")
	if !running || !m.Enabled || len(m.HTTPChecks) != 1 || len(m.PortChecks) != 0 {
		t.Errorf("rule monitoring not applied: running=%v %+v", running, m)
	}
	all, err := monCfg.All()
	if err != nil {
		t.Fatalf("monitor configs: %v", err)
	}
	if p := all["web"]; !p.Enabled || len(p.HTTPChecks) != 1 {
		t.Errorf("rule monitoring not persisted: %+v", p)
	}
}

// TestUpdateMonitoringOnlyRunsPostDeployChecks 仅监控变化、块里带 postDeployChecks：
// 冒烟检查照常跑一次（否则没法给一个未改动的服务加一条冒烟检查来验证），操作
// 随后收尾；服务块与线上等价，引擎仍不写。
func TestUpdateMonitoringOnlyRunsPostDeployChecks(t *testing.T) {
	o, fake, _, _ := newMonitoringOrch(t)
	// fake 的节点表为空：冒烟检查找不到节点地址而跳过——这里只验证它被调起、
	// 操作能走到终态。
	cfg, err := config.LoadBytes("deploy.yaml", []byte(
		"service:\n  name: web\n  image: app:1\n  env:\n    - A=1\nmonitoring:\n  enabled: true\n  postDeployChecks:\n    - url: https://example.internal/health\n"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	op, err := o.Update(context.Background(), "web", cfg)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	final := waitForTerminalOp(t, o, op.ID)
	if final.Status != OpStatusDone {
		t.Fatalf("status = %q, want done (err=%q, steps=%v)", final.Status, final.Error, final.Steps)
	}
	if !strings.Contains(strings.Join(final.Steps, "\n"), "post-deploy") {
		t.Errorf("post-deploy checks were not run on the monitoring-only path: %v", final.Steps)
	}
	if evts := fake.snapshotEvents(); len(evts) != 0 {
		t.Errorf("engine must not be written with an equivalent service config: %v", evts)
	}
}

// ruleMonitoringYAML 是一条已注册的端口探测块，缩进与反解预填一致（4 空格）。
const ruleMonitoringYAML = "monitoring:\n    enabled: true\n    portChecks:\n        - port: \"8080\"\n"

// seedRunningRule 让编排器自己注册这条规则（而不是直接塞给注册器），使它记住
// 「这个块的探测正在运行」；返回去掉 `monitoring: {}` 的预填文本。
func seedRunningRule(t *testing.T, o *Orchestrator, reg *probeRegistrar) string {
	t.Helper()
	seed, err := config.LoadBytes("deploy.yaml", []byte("service:\n    name: web\n    image: app:1\n"+ruleMonitoringYAML))
	if err != nil {
		t.Fatalf("load rule: %v", err)
	}
	o.registerMonitor(seed)
	o.saveMonitoring("web", seed.Monitoring)
	reg.calls = 0
	return strings.Replace(livePrefill(t), "monitoring: {}\n", "", 1)
}

// livePrefill 是服务 web 线上 spec 的反解文本去掉空监控块的形态（编辑弹窗预填
// 的 service 部分，与 newMonitoringOrch 建的线上服务等价）。
func livePrefill(t *testing.T) string {
	t.Helper()
	body, err := yaml.Marshal(&config.Config{Service: config.Service{Name: "web", Image: "app:1", Env: []string{"A=1"}}})
	if err != nil {
		t.Fatalf("marshal prefill: %v", err)
	}
	return string(body)
}

// TestUpdateUnchangedMonitoringIsNotReregistered 预填带上了正在生效的监控块：
// 提交时监控块原样回来，不管 service 块改没改，都不能重新注册探测——
// Register 会取消并重启探测任务，日志检查一重启就从全部历史日志重读、把旧匹配
// 再报一遍。service 块也没变时就是纯粹的 no-op。
func TestUpdateUnchangedMonitoringIsNotReregistered(t *testing.T) {
	o, fake, reg, _ := newMonitoringOrch(t)
	prefill := seedRunningRule(t, o, reg)
	ctx := context.Background()

	// (a) 保存不改内容：no-op，引擎不写，探测不动
	cfg, err := config.LoadBytes("deploy.yaml", []byte(prefill+ruleMonitoringYAML))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	op, err := o.Update(ctx, "web", cfg)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if op.Status != OpStatusDone || len(fake.snapshotEvents()) != 0 {
		t.Errorf("unchanged save: status=%q engine writes=%v, want done and none", op.Status, fake.snapshotEvents())
	}
	if reg.calls != 0 {
		t.Errorf("unchanged save re-registered the probes %d time(s)", reg.calls)
	}

	// (b) 只改了 service 块（env）：引擎更新，探测仍不重启
	edited := strings.Replace(prefill, "- A=1", "- A=2", 1)
	cfg, err = config.LoadBytes("deploy.yaml", []byte(edited+ruleMonitoringYAML))
	if err != nil {
		t.Fatalf("load edited: %v", err)
	}
	op, err = o.Update(ctx, "web", cfg)
	if err != nil {
		t.Fatalf("update edited: %v", err)
	}
	if final := waitForTerminalOp(t, o, op.ID); final.Status != OpStatusHealthy {
		t.Fatalf("edited save: status = %q (err=%q, steps=%v)", final.Status, final.Error, final.Steps)
	}
	if evts := fake.snapshotEvents(); len(evts) != 1 {
		t.Errorf("edited save: engine writes = %v, want exactly one", evts)
	}
	if reg.calls != 0 {
		t.Errorf("edited save re-registered the probes %d time(s); the block did not change", reg.calls)
	}
	if m, running := reg.probes("web"); !running || len(m.PortChecks) != 1 {
		t.Errorf("probes not running after an edit that carried the same block: %v %+v", running, m)
	}
}

// TestUpdateChangedMonitoringIsReregistered 监控块确实变了：重新注册并落盘。
func TestUpdateChangedMonitoringIsReregistered(t *testing.T) {
	o, _, reg, monCfg := newMonitoringOrch(t)
	prefill := seedRunningRule(t, o, reg)

	changed := strings.Replace(ruleMonitoringYAML, `"8080"`, `"9090"`, 1)
	cfg, err := config.LoadBytes("deploy.yaml", []byte(prefill+changed))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := o.Update(context.Background(), "web", cfg); err != nil {
		t.Fatalf("update: %v", err)
	}
	if reg.calls != 1 {
		t.Fatalf("a changed monitoring block must be re-registered exactly once, got %d", reg.calls)
	}
	m, _ := reg.probes("web")
	if len(m.PortChecks) != 1 || m.PortChecks[0].Port != "9090" {
		t.Errorf("new block not applied: %+v", m)
	}
	all, err := monCfg.All()
	if err != nil {
		t.Fatalf("monitor configs: %v", err)
	}
	if p := all["web"]; len(p.PortChecks) != 1 || p.PortChecks[0].Port != "9090" {
		t.Errorf("new block not persisted: %+v", p)
	}
}

// TestRestoreMonitorsMarksRunning 启动重建注册过的块，算作「正在运行」：之后带着
// 同一个块保存不会再次重启探测。
func TestRestoreMonitorsMarksRunning(t *testing.T) {
	o, _, reg, monCfg := newMonitoringOrch(t)
	seed, err := config.LoadBytes("deploy.yaml", []byte("service:\n    name: web\n    image: app:1\n"+ruleMonitoringYAML))
	if err != nil {
		t.Fatalf("load rule: %v", err)
	}
	if err := monCfg.Put("web", seed.Monitoring); err != nil {
		t.Fatalf("persist rule: %v", err)
	}
	if restored, _, err := o.RestoreMonitors(context.Background()); err != nil || restored != 1 {
		t.Fatalf("restore = %d, %v; want 1, nil", restored, err)
	}
	prefill := strings.Replace(livePrefill(t), "monitoring: {}\n", "", 1)
	cfg, err := config.LoadBytes("deploy.yaml", []byte(prefill+ruleMonitoringYAML))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	op, err := o.Update(context.Background(), "web", cfg)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if op.Status != OpStatusDone {
		t.Fatalf("status = %q, want done (steps %v)", op.Status, op.Steps)
	}
	if _, running := reg.probes("web"); !running {
		t.Fatal("restored probes must keep running")
	}
	if reg.calls != 1 {
		t.Errorf("Register calls = %d, want 1 (the restore itself); an unchanged block must not re-register", reg.calls)
	}
}

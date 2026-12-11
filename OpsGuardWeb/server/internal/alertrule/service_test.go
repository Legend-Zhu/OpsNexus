package alertrule

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/cluster"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
	pb "gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/workerproxy/pb"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// alertWorkerServer 是 alertrule 测试用的 mock Worker。实现:
//   - Self: 返回 manager（兼容任何潜在探测）
//   - GetService: 返回单个 docker 原生 service（nginx:alpine, 2/2 副本）及其
//     反解配置（configYaml，默认 liveConfig）；configYaml 为空模拟 Worker 反解
//     失败；notFound=true 时对所有服务返回 codes.NotFound（模拟服务不存在）
//   - Update: 记录被调用次数与历次 config，返回 healthy 操作
//
// 其余 RPC 走 UnimplementedManagementServiceServer。
type alertWorkerServer struct {
	pb.UnimplementedManagementServiceServer
	updated    atomic.Int32
	lastConfig atomic.Pointer[string]
	notFound   atomic.Bool
	configYaml atomic.Pointer[string]
}

// liveConfig 是 mock Worker 反解出的线上配置：带 env / mounts 等只有 swarm spec
// 才有的字段，以 `monitoring: {}` 结尾（引擎不承载监控）。
const liveConfig = `service:
    name: web
    image: nginx:alpine
    env:
        - A=1
    mounts:
        - {type: bind, source: /srv/data, target: /data}
    mode: replicated
    replicas: 2
    imagePullPolicy: missing
monitoring: {}
`

func (m *alertWorkerServer) Self(context.Context, *pb.Empty) (*pb.SelfInfo, error) {
	return &pb.SelfInfo{
		NodeId: "n1", Hostname: "h1", Role: "manager",
		Leader: true, State: "ready", SwarmManager: true,
	}, nil
}

func (m *alertWorkerServer) GetService(_ context.Context, req *pb.GetServiceRequest) (*pb.ServiceDetail, error) {
	if m.notFound.Load() {
		return nil, status.Error(codes.NotFound, "service "+req.GetName()+" not found")
	}
	// 旧 HTTP mock 把 {service, tasks, running, desired, healthy} 作为一个 JSON
	// 对象返回。gRPC 的 ServiceDetail 拆成 service_json（单个 dockerService，
	// mapWorkload 解码）+ tasks_json（[]dockerTask）+ running/desired/healthy。
	svcJSON, _ := json.Marshal(map[string]any{
		"ID": "s1",
		"Spec": map[string]any{
			"Name":         req.GetName(),
			"TaskTemplate": map[string]any{"ContainerSpec": map[string]any{"Image": "nginx:alpine"}},
			"Mode":         map[string]any{"Replicated": map[string]any{"Replicas": 2}},
		},
		"ServiceStatus": map[string]any{"RunningTasks": 2, "DesiredTasks": 2},
	})
	configYaml := ""
	if p := m.configYaml.Load(); p != nil {
		configYaml = *p
	}
	return &pb.ServiceDetail{
		ServiceJson: svcJSON,
		TasksJson:   []byte("[]"),
		Running:     2,
		Desired:     2,
		Healthy:     2,
		ConfigYaml:  configYaml,
	}, nil
}

func (m *alertWorkerServer) Update(_ context.Context, req *pb.UpdateRequest) (*pb.Operation, error) {
	// 记录被调用次数与历次 config 体（测试断言下发内容用）。
	m.updated.Add(1)
	cfg := string(req.GetConfigBody())
	m.lastConfig.Store(&cfg)
	return &pb.Operation{
		Id: "op1", Type: "update", Service: req.GetName(), Status: "healthy",
	}, nil
}

// setReverseConfig 设定 GetService 返回的反解配置；空串模拟 Worker 反解失败。
func (m *alertWorkerServer) setReverseConfig(yamlText string) {
	m.configYaml.Store(&yamlText)
}

// startGRPCWorker 在随机 TCP 端口上启动一个真实 gRPC 服务器，返回其
// http://127.0.0.1:<port> URL（workerproxy.New 经 grpcTarget 拨号会剥掉 scheme）。
// cleanup 注册到 t.Cleanup。
func startGRPCWorker(t *testing.T, srv pb.ManagementServiceServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := grpc.NewServer()
	pb.RegisterManagementServiceServer(s, srv)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(func() { s.GracefulStop() })
	return "http://" + lis.Addr().String()
}

func newTestRule(t *testing.T) (*Service, *alertWorkerServer, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ogw-test"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	srv := &alertWorkerServer{}
	url := startGRPCWorker(t, srv)
	srv.setReverseConfig(liveConfig)

	cs := cluster.New(st)
	if err := st.PutCluster(&store.Cluster{Name: "dev", WorkerURL: url, Status: store.ClusterOnline}); err != nil {
		t.Fatalf("put cluster: %v", err)
	}
	return New(st, cs), srv, st
}

// TestUpsertValidate 校验：阈值范围/必填字段。
func TestUpsertValidate(t *testing.T) {
	svc, _, _ := newTestRule(t)
	// 非法阈值
	_, err := svc.Upsert(&store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		ResourceThresholds: []store.ResourceThreshold{{Metric: "cpu", Threshold: 150}},
	}})
	if err == nil {
		t.Fatal("threshold >100 should be rejected")
	}
	// 非法 metric
	_, err = svc.Upsert(&store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		ResourceThresholds: []store.ResourceThreshold{{Metric: "disk", Threshold: 80}},
	}})
	if err == nil {
		t.Fatal("unknown metric should be rejected")
	}
	// 合法
	r, err := svc.Upsert(&store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		ResourceThresholds: []store.ResourceThreshold{{Metric: "cpu", Threshold: 85}},
	}})
	if err != nil || r == nil || r.UpdatedAt.IsZero() {
		t.Fatalf("upsert: %v %+v", err, r)
	}
}

// pushedConfig 解析下发给 Worker（或落进快照）的配置体，返回根映射。
func pushedConfig(t *testing.T, text string) map[string]any {
	t.Helper()
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(text), &cfg); err != nil {
		t.Fatalf("unmarshal config: %v\n%s", err, text)
	}
	return cfg
}

// assertServiceBlockKept 下发配置的 service 块必须与线上配置逐字段相同：Update
// 是全量替换，这里少一个字段，线上就少一个字段。
func assertServiceBlockKept(t *testing.T, pushed map[string]any) {
	t.Helper()
	live := pushedConfig(t, liveConfig)
	if !reflect.DeepEqual(pushed["service"], live["service"]) {
		l, _ := yaml.Marshal(pushed["service"])
		w, _ := yaml.Marshal(live["service"])
		t.Fatalf("service block of the pushed config differs from the live one:\n got: %s\nwant: %s", l, w)
	}
}

// TestApplyPushToWorker 规则下发：规则的 monitoring 块换进线上配置 → Worker Update
// 被调用。下发的配置必须 (1) 键名符合 Worker 契约——小写键（portchecks…）会被
// Worker 的严格解析拒收，规则根本到不了服务上；(2) 服务块原样保留（env /
// mounts 等只有 swarm spec 才有的字段不能被裁掉）；(3) enabled 显式出现。
func TestApplyPushToWorker(t *testing.T) {
	svc, srv, _ := newTestRule(t)
	r := &store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		Enabled:            true,
		PortChecks:         []store.PortCheck{{Port: "8080"}},
		HTTPChecks:         []store.HTTPCheck{{URL: "http://localhost:8080/health", ExpectedStatus: []int{200}, ExpectedBody: "ok"}},
		LogChecks:          []store.LogCheck{{Pattern: "ERROR"}},
		ResourceThresholds: []store.ResourceThreshold{{Metric: "cpu", Threshold: 85}},
	}}
	if err := svc.Apply(context.Background(), r); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// 本地副本持久化
	got, err := svc.Get("dev", "web")
	if err != nil || got == nil {
		t.Fatalf("get: %v", err)
	}
	if got.Monitoring.ResourceThresholds[0].Threshold != 85 {
		t.Fatalf("monitoring not persisted: %+v", got)
	}

	last := srv.lastConfig.Load()
	if last == nil {
		t.Fatal("no Update config captured")
	}
	// 区分大小写地找全小写键：合法键是驼峰的 portChecks 等
	for _, lowercase := range []string{"portchecks", "httpchecks", "logchecks", "resourcethresholds", "expectedstatus", "expectedbody"} {
		if strings.Contains(*last, lowercase) {
			t.Errorf("pushed config uses lowercase key %q the Worker rejects:\n%s", lowercase, *last)
		}
	}
	for _, want := range []string{"enabled: true", "portChecks:", "httpChecks:", "expectedStatus:", "expectedBody:", "logChecks:", "resourceThresholds:"} {
		if !strings.Contains(*last, want) {
			t.Errorf("pushed config missing %q:\n%s", want, *last)
		}
	}
	assertServiceBlockKept(t, pushedConfig(t, *last))
}

// TestMonitoringBlockWorkerContract 规则块序列化成配置文本时键名必须与 Worker
// 配置契约一致；enabled 必须显式出现——Worker 靠「有没有写 enabled 键」区分
// 「明确停用」和「没提监控」，omitempty 掉 false 就等于没发。
func TestMonitoringBlockWorkerContract(t *testing.T) {
	for _, m := range []store.Monitoring{{Enabled: false}, {Enabled: true}, {}} {
		block, err := monitoringBlock(m)
		if err != nil {
			t.Fatalf("monitoringBlock(%+v): %v", m, err)
		}
		text, err := yaml.Marshal(block)
		if err != nil {
			t.Fatalf("marshal block: %v", err)
		}
		if _, hasEnabled := pushedConfig(t, string(text))["enabled"]; !hasEnabled {
			t.Errorf("enabled missing for %+v: %q", m, text)
		}
	}
	block, err := monitoringBlock(store.Monitoring{
		Enabled: true,
		PortChecks: []store.PortCheck{
			{Port: "8080"},
			{Port: "8443", Protocol: "tcp", Interval: "10s", Timeout: "3s", Retries: 2},
		},
		HTTPChecks:         []store.HTTPCheck{{URL: "http://localhost/health", ExpectedStatus: []int{200}, ExpectedBody: "ok"}},
		LogChecks:          []store.LogCheck{{Pattern: "ERROR"}},
		ResourceThresholds: []store.ResourceThreshold{{Metric: "cpu", Threshold: 85}},
	})
	if err != nil {
		t.Fatalf("monitoringBlock: %v", err)
	}
	text, _ := yaml.Marshal(block)
	for _, want := range []string{"enabled: true", "portChecks:", "httpChecks:", "expectedStatus:", "logChecks:", "resourceThresholds:"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("block missing %q:\n%s", want, text)
		}
	}
	// 空检查项不输出（只留有内容的键）
	if strings.Contains(string(text), "[]") || strings.Contains(string(text), "{}") {
		t.Errorf("empty lists/maps leaked into the block:\n%s", text)
	}
}

// TestDeleteNotFound 删除不存在 → ErrNotFound。
func TestDeleteNotFound(t *testing.T) {
	svc, _, _ := newTestRule(t)
	if _, err := svc.Delete(context.Background(), "dev", "nope", false); err == nil {
		t.Fatal("delete missing should fail")
	} else {
		var nf ErrNotFound
		if !errors.As(err, &nf) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
}

// TestDeleteStopsSwarmMonitoring 删除已下发的 swarm 规则：
// 下发带 enabled: false 的禁用配置后删除规则；配置快照里的监控块同步为禁用。
func TestDeleteStopsSwarmMonitoring(t *testing.T) {
	svc, srv, st := newTestRule(t)
	if err := st.PutServiceConfig("dev", "web", "service:\n  name: web\n  image: nginx:alpine\n  env:\n    - A=1\nmonitoring:\n  enabled: true\n  portChecks:\n    - port: \"8080\"\n"); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	r := &store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		Enabled:            true,
		ResourceThresholds: []store.ResourceThreshold{{Metric: "cpu", Threshold: 85}},
	}}
	if err := svc.Apply(context.Background(), r); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if srv.updated.Load() != 1 {
		t.Fatalf("apply should call Update once, got %d", srv.updated.Load())
	}

	res, err := svc.Delete(context.Background(), "dev", "web", false)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !res.Stopped || res.StopErr != "" {
		t.Fatalf("want stopped without error, got %+v", res)
	}
	// 第二次 Update：禁用配置
	if srv.updated.Load() != 2 {
		t.Fatalf("delete should push disabled config, Update calls = %d", srv.updated.Load())
	}
	last := srv.lastConfig.Load()
	if last == nil {
		t.Fatal("no Update config captured")
	}
	pushed := pushedConfig(t, *last)
	// 监控块只有显式的 enabled: false（Worker 据此停探测并落盘禁用态）
	if mon, ok := pushed["monitoring"].(map[string]any); !ok || !reflect.DeepEqual(mon, map[string]any{"enabled": false}) {
		t.Fatalf("pushed config should carry exactly `monitoring: {enabled: false}`, got:\n%s", *last)
	}
	// 停监控不能动服务本身
	assertServiceBlockKept(t, pushed)

	// 规则记录已删
	got, err := svc.Get("dev", "web")
	if err != nil || got != nil {
		t.Fatalf("rule should be deleted, got %+v err=%v", got, err)
	}
	// 快照里的监控块同步为禁用
	sc, err := st.GetServiceConfig("dev", "web")
	if err != nil || sc == nil {
		t.Fatalf("snapshot: %v %+v", err, sc)
	}
	snap := pushedConfig(t, sc.Config)
	if mon, ok := snap["monitoring"].(map[string]any); !ok || !reflect.DeepEqual(mon, map[string]any{"enabled": false}) {
		t.Fatalf("snapshot monitoring should be synced to disabled, got:\n%s", sc.Config)
	}
	if env, ok := snap["service"].(map[string]any)["env"]; !ok || !reflect.DeepEqual(env, []any{"A=1"}) {
		t.Fatalf("snapshot service block must be left alone, got:\n%s", sc.Config)
	}
}

// TestApplySyncsSnapshotMonitoring 规则下发成功后，配置快照里的 monitoring 块同步
// 为规则内容（快照的服务块不动）——否则下次 service_get → service_update 会拿
// 快照里的旧监控块把规则覆盖回去。
func TestApplySyncsSnapshotMonitoring(t *testing.T) {
	svc, _, st := newTestRule(t)
	if err := st.PutServiceConfig("dev", "web", "service:\n  name: web\n  image: nginx:1.24\n  env:\n    - OLD=1\nmonitoring:\n  enabled: true\n  portChecks:\n    - port: \"80\"\n"); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	r := &store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		Enabled:    true,
		HTTPChecks: []store.HTTPCheck{{URL: "http://localhost:8080/health"}},
	}}
	if err := svc.Apply(context.Background(), r); err != nil {
		t.Fatalf("apply: %v", err)
	}
	sc, err := st.GetServiceConfig("dev", "web")
	if err != nil || sc == nil {
		t.Fatalf("snapshot: %v %+v", err, sc)
	}
	snap := pushedConfig(t, sc.Config)
	wantMon := map[string]any{"enabled": true, "httpChecks": []any{map[string]any{"url": "http://localhost:8080/health"}}}
	if !reflect.DeepEqual(snap["monitoring"], wantMon) {
		t.Fatalf("snapshot monitoring = %v, want %v:\n%s", snap["monitoring"], wantMon, sc.Config)
	}
	// 快照的服务块是它自己的（部署时的配置），不拿线上的覆盖
	if env, ok := snap["service"].(map[string]any)["env"]; !ok || !reflect.DeepEqual(env, []any{"OLD=1"}) {
		t.Fatalf("snapshot service block must be left alone, got:\n%s", sc.Config)
	}
}

// TestApplyWithoutReverseTranslatedSpecRefuses Worker 反解不了线上 spec：拒绝下发
// ——继续下发就得用一份残缺配置整体替换服务。规则不落库；删除规则视为停止失败、
// 规则保留（force 仍可强删）。
func TestApplyWithoutReverseTranslatedSpecRefuses(t *testing.T) {
	svc, srv, _ := newTestRule(t)
	srv.setReverseConfig("")

	r := &store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		Enabled: true, PortChecks: []store.PortCheck{{Port: "8080"}},
	}}
	err := svc.Apply(context.Background(), r)
	if err == nil || !strings.Contains(err.Error(), "反解") {
		t.Fatalf("apply must refuse without a reverse-translated spec, got %v", err)
	}
	if srv.updated.Load() != 0 {
		t.Fatalf("Worker Update must not be called, got %d", srv.updated.Load())
	}
	if got, _ := svc.Get("dev", "web"); got != nil {
		t.Fatalf("rule must not be persisted on a failed apply: %+v", got)
	}

	if _, err := svc.Upsert(r); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := svc.Delete(context.Background(), "dev", "web", false); err == nil {
		t.Fatal("delete must report stop failure instead of pushing a stripped spec")
	} else if !errors.As(err, new(ErrStopFailed)) {
		t.Fatalf("want ErrStopFailed, got %v", err)
	}
	if srv.updated.Load() != 0 {
		t.Fatalf("Worker Update must not be called on delete either, got %d", srv.updated.Load())
	}
	if got, _ := svc.Get("dev", "web"); got == nil {
		t.Fatal("rule should be kept on stop failure")
	}
}

// TestDeleteClearsInventoryMonitoring 删除纳管规则：清除清单条目的监控声明。
func TestDeleteClearsInventoryMonitoring(t *testing.T) {
	svc, srv, st := newTestRule(t)
	srv.notFound.Store(true) // 非 swarm 服务

	// 集群清单中带启用监控的条目
	rec, err := st.GetCluster("dev")
	if err != nil || rec == nil {
		t.Fatalf("get cluster: %v", err)
	}
	rec.Inventory = &store.InventoryConfig{Items: []store.InventoryItem{{
		Name: "hostapp", Type: "host-service", Ref: "10.0.0.1",
		Monitoring: &store.Monitoring{Enabled: true, PortChecks: []store.PortCheck{{Port: "8080"}}},
	}}}
	if err := st.PutCluster(rec); err != nil {
		t.Fatalf("put cluster: %v", err)
	}
	if _, err := svc.Upsert(&store.AlertRule{Cluster: "dev", Service: "hostapp", Monitoring: store.Monitoring{
		Enabled:    true,
		PortChecks: []store.PortCheck{{Port: "8080"}},
	}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	res, err := svc.Delete(context.Background(), "dev", "hostapp", false)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !res.Stopped {
		t.Fatalf("want stopped, got %+v", res)
	}
	if srv.updated.Load() != 0 {
		t.Fatalf("inventory path should not call Worker Update, got %d", srv.updated.Load())
	}
	// 清单条目监控声明已清除，其余字段不变
	rec, err = st.GetCluster("dev")
	if err != nil || rec == nil || rec.Inventory == nil || len(rec.Inventory.Items) != 1 {
		t.Fatalf("inventory lost: %v %+v", err, rec)
	}
	item := rec.Inventory.Items[0]
	if item.Monitoring != nil {
		t.Fatalf("item monitoring should be cleared, got %+v", item.Monitoring)
	}
	if item.Name != "hostapp" || item.Ref != "10.0.0.1" {
		t.Fatalf("item fields should be preserved: %+v", item)
	}
	// 规则记录已删
	got, err := svc.Get("dev", "hostapp")
	if err != nil || got != nil {
		t.Fatalf("rule should be deleted, got %+v err=%v", got, err)
	}
}

// TestDeleteFailFastAndForce Worker 不可达：默认删除失败且规则保留；
// force 强删成功并如实报告监控未停止。
func TestDeleteFailFastAndForce(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ogw-test"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	// 无 Worker 监听：端口 1 连接被拒（快速失败，区别于超时）
	if err := st.PutCluster(&store.Cluster{Name: "dev", WorkerURL: "http://127.0.0.1:1", Status: store.ClusterOnline}); err != nil {
		t.Fatalf("put cluster: %v", err)
	}
	svc := New(st, cluster.New(st))
	if _, err := svc.Upsert(&store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		Enabled: true, PortChecks: []store.PortCheck{{Port: "80"}},
	}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	// 非 force：失败且规则保留
	_, err = svc.Delete(context.Background(), "dev", "web", false)
	if err == nil {
		t.Fatal("delete should fail when worker unreachable")
	}
	var sf ErrStopFailed
	if !errors.As(err, &sf) {
		t.Fatalf("want ErrStopFailed, got %v", err)
	}
	got, _ := svc.Get("dev", "web")
	if got == nil {
		t.Fatal("rule should be kept on stop failure")
	}

	// force：强删，报告未停止
	res, err := svc.Delete(context.Background(), "dev", "web", true)
	if err != nil {
		t.Fatalf("force delete: %v", err)
	}
	if res.Stopped || res.StopErr == "" {
		t.Fatalf("want stopped=false with stopError, got %+v", res)
	}
	got, _ = svc.Get("dev", "web")
	if got != nil {
		t.Fatal("rule should be deleted with force")
	}
}

// TestRemoveClusterPurgesRules 集群删除回调：清理该集群全部规则，其他集群不受影响。
func TestRemoveClusterPurgesRules(t *testing.T) {
	svc, _, st := newTestRule(t)
	if err := st.PutCluster(&store.Cluster{Name: "prod", WorkerURL: "http://127.0.0.1:1", Status: store.ClusterOnline}); err != nil {
		t.Fatalf("put cluster: %v", err)
	}
	if _, err := svc.Upsert(&store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{Enabled: true}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := svc.Upsert(&store.AlertRule{Cluster: "dev", Service: "db", Monitoring: store.Monitoring{Enabled: true}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := svc.Upsert(&store.AlertRule{Cluster: "prod", Service: "web", Monitoring: store.Monitoring{Enabled: true}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	if err := svc.RemoveCluster("dev"); err != nil {
		t.Fatalf("remove cluster rules: %v", err)
	}
	devRules, err := svc.List("dev")
	if err != nil || len(devRules) != 0 {
		t.Fatalf("dev rules should be purged, got %+v err=%v", devRules, err)
	}
	prodRules, err := svc.List("prod")
	if err != nil || len(prodRules) != 1 || prodRules[0].Service != "web" {
		t.Fatalf("prod rules should be intact, got %+v err=%v", prodRules, err)
	}
}

// TestDeleteClusterGone 集群已删除：无生效点，直接删规则。
func TestDeleteClusterGone(t *testing.T) {
	svc, _, st := newTestRule(t)
	if _, err := svc.Upsert(&store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		Enabled: true, PortChecks: []store.PortCheck{{Port: "80"}},
	}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := st.DeleteCluster("dev"); err != nil {
		t.Fatalf("delete cluster: %v", err)
	}
	res, err := svc.Delete(context.Background(), "dev", "web", false)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !res.Stopped {
		t.Fatalf("want stopped=true for gone cluster, got %+v", res)
	}
}

// TestPrefillMonitoring 编辑预填的监控块：预填没带监控（线上 spec 反解结果的
// 形态）时取告警规则；预填已带（快照里最近一次实际下发的）则原样不动；没有规则、
// 或规则是空的（既没检查项也没启用），都不改预填。
func TestPrefillMonitoring(t *testing.T) {
	svc, _, _ := newTestRule(t)
	for _, r := range []*store.AlertRule{
		{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{Enabled: true, PortChecks: []store.PortCheck{{Port: "8080"}}}},
		{Cluster: "dev", Service: "paused", Monitoring: store.Monitoring{PortChecks: []store.PortCheck{{Port: "8080"}}}}, // 停用但带检查项
		{Cluster: "dev", Service: "empty", Monitoring: store.Monitoring{}},
	} {
		if _, err := svc.Upsert(r); err != nil {
			t.Fatalf("upsert %s: %v", r.Service, err)
		}
	}

	// 反解预填 + 规则：service 块不动，监控块换上规则
	got := pushedConfig(t, svc.PrefillMonitoring("dev", "web", liveConfig))
	want := map[string]any{"enabled": true, "portChecks": []any{map[string]any{"port": "8080"}}}
	if !reflect.DeepEqual(got["monitoring"], want) {
		t.Fatalf("monitoring = %v, want %v", got["monitoring"], want)
	}
	assertServiceBlockKept(t, got)

	// 停用的规则也展示（带检查项）：用户能从这里把它重新启用
	if mon := pushedConfig(t, svc.PrefillMonitoring("dev", "paused", liveConfig))["monitoring"]; !reflect.DeepEqual(mon, map[string]any{"enabled": false, "portChecks": []any{map[string]any{"port": "8080"}}}) {
		t.Fatalf("paused rule monitoring = %v", mon)
	}

	// 预填已经带了监控块（快照里的）：以它为准，规则不得覆盖
	withOwn := strings.Replace(liveConfig, "monitoring: {}\n",
		"monitoring:\n    enabled: true\n    httpChecks:\n        - url: http://localhost:9090/health\n", 1)
	if got := svc.PrefillMonitoring("dev", "web", withOwn); got != withOwn {
		t.Fatalf("a prefill that already carries monitoring must be returned unchanged:\n%s", got)
	}

	// 没有规则、空规则：原样返回
	for _, name := range []string{"nobody", "empty"} {
		if got := svc.PrefillMonitoring("dev", name, liveConfig); got != liveConfig {
			t.Fatalf("%s: prefill must be returned unchanged, got:\n%s", name, got)
		}
	}
	if got := svc.PrefillMonitoring("dev", "web", ""); got != "" {
		t.Fatalf("empty prefill must stay empty, got %q", got)
	}
}

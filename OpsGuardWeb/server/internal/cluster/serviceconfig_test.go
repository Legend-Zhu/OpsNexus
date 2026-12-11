package cluster

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
)

// liveService 是 Worker 从线上 spec 反解出的服务块（收编、编辑预填的底稿）。
const liveService = `service:
    name: web
    image: nginx:alpine
    env:
        - A=2
    mode: replicated
    replicas: 1
    imagePullPolicy: missing
`

// storedMonitoring 是配置快照里的监控块：monitoring 只存在于配置库。
const storedMonitoring = `monitoring:
  enabled: true
  portChecks:
    - port: "8080"
      interval: 10s
  httpChecks:
    - url: http://localhost:8080/health
      expectedStatus: [200]
`

// liveReverse 是反解结果的完整形态：以 `monitoring: {}` 结尾——swarm spec 不
// 承载监控。
const liveReverse = liveService + "monitoring: {}\n"

// snapshotWithMonitoring 是带监控块的配置快照。
const snapshotWithMonitoring = "service:\n  name: web\n  image: nginx:alpine\n  env:\n    - A=1\n" + storedMonitoring

// parseConfig 把配置体（YAML / JSON）解析成通用映射：经 JSON 往返一次得到可
// DeepEqual 的规范形态。
func parseConfig(t *testing.T, text string) map[string]any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("parse config: %v\n%s", err, text)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal config: %v\n%s", err, text)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("config root is not a mapping: %v\n%s", err, text)
	}
	return cfg
}

func TestPreserveMonitoring(t *testing.T) {
	cases := []struct {
		name     string
		incoming string
		stored   string
		// want 非空：断言输出与它等价；为空：断言输出与 incoming 逐字节相同
		want string
	}{
		{
			name:     "adopt: live service block + stored monitoring",
			incoming: liveReverse,
			stored:   snapshotWithMonitoring,
			want:     liveService + storedMonitoring,
		},
		{
			name:     "incoming without a monitoring key gets the block appended",
			incoming: liveService,
			stored:   snapshotWithMonitoring,
			want:     liveService + storedMonitoring,
		},
		{
			name:     "incoming that carries its own monitoring wins",
			incoming: liveService + strings.Replace(storedMonitoring, `"8080"`, `"9090"`, 1),
			stored:   snapshotWithMonitoring,
		},
		{
			name:     "an explicit disable in incoming is a statement and is kept",
			incoming: liveService + "monitoring:\n    enabled: false\n",
			stored:   snapshotWithMonitoring,
		},
		{
			name:     "stored without monitoring leaves incoming untouched",
			incoming: liveReverse,
			stored:   "service:\n  name: web\n  image: nginx:alpine\n",
		},
		{
			name:     "stored with an empty monitoring leaves incoming untouched",
			incoming: liveReverse,
			stored:   "service:\n  name: web\nmonitoring: {}\n",
		},
		{
			name:     "stored with a null monitoring leaves incoming untouched",
			incoming: liveReverse,
			stored:   "service:\n  name: web\nmonitoring:\n",
		},
		{
			name:     "unparseable incoming is handed back as is",
			incoming: "service: [unclosed",
			stored:   snapshotWithMonitoring,
		},
		{
			name:     "unparseable stored leaves incoming untouched",
			incoming: liveReverse,
			stored:   "service: [unclosed",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := PreserveMonitoring(c.incoming, c.stored)
			if c.want == "" {
				if got != c.incoming {
					t.Fatalf("incoming must be returned unchanged\n got: %q\nwant: %q", got, c.incoming)
				}
				return
			}
			if !reflect.DeepEqual(parseConfig(t, got), parseConfig(t, c.want)) {
				t.Fatalf("merged config =\n%s\nwant equivalent to\n%s", got, c.want)
			}
		})
	}
}

// TestPreserveMonitoringKeepsFormattingWhenNothingToMerge 没有监控块要保留时，
// 配置文本一个字节都不能动（快照是「与部署请求一致」的原文）。
func TestPreserveMonitoringKeepsFormattingWhenNothingToMerge(t *testing.T) {
	incoming := "# 顶部注释\nservice:\n  name:   web    # 行尾注释\n  image: nginx:alpine\n"
	for _, stored := range []string{"", "service:\n  name: web\nmonitoring: {}\n"} {
		if got := PreserveMonitoring(incoming, stored); got != incoming {
			t.Fatalf("stored %q: incoming must be returned unchanged\n got: %q\nwant: %q", stored, got, incoming)
		}
	}
}

// TestPreserveMonitoringCarriesKeyComment 快照里的说明注释写在 monitoring: 键的
// 上方（前端从告警规则恢复监控时的写法）：并块时跟着块一起带过去。
func TestPreserveMonitoringCarriesKeyComment(t *testing.T) {
	const note = "# 监控配置已从告警规则恢复（无配置快照，防止编辑后监控丢失）"
	stored := "service:\n  name: web\n" + note + "\nmonitoring:\n  enabled: true\n"
	got := PreserveMonitoring(liveReverse, stored)
	if !strings.Contains(got, note+"\nmonitoring:") {
		t.Fatalf("key comment not carried:\n%s", got)
	}
	// 块在原位替换（配置末尾），服务块不动
	if !strings.HasSuffix(got, note+"\nmonitoring:\n    enabled: true\n") {
		t.Fatalf("monitoring block should replace the empty one in place:\n%s", got)
	}
	if !reflect.DeepEqual(parseConfig(t, got)["service"], parseConfig(t, liveService)["service"]) {
		t.Fatalf("service block changed:\n%s", got)
	}
	// incoming 根本没有 monitoring 键：键和注释一起追加到末尾
	got = PreserveMonitoring(liveService, stored)
	if !strings.HasSuffix(got, note+"\nmonitoring:\n    enabled: true\n") {
		t.Fatalf("monitoring block should be appended at the end:\n%s", got)
	}
}

// TestPreserveMonitoringJSONIncoming JSON 形态的配置并块后仍是合法 JSON（Worker
// 契约接受 YAML/JSON 两种载体）：往流式文档里插块级 YAML 块会得到两不像。
func TestPreserveMonitoringJSONIncoming(t *testing.T) {
	incoming := `{"service":{"name":"web","image":"nginx:alpine"},"monitoring":{}}`
	got := PreserveMonitoring(incoming, snapshotWithMonitoring)
	if !json.Valid([]byte(got)) {
		t.Fatalf("merged config is not valid JSON: %s", got)
	}
	if got == incoming {
		t.Fatal("monitoring block was not merged into the JSON config")
	}
	merged := parseConfig(t, got)
	if !reflect.DeepEqual(merged["monitoring"], parseConfig(t, storedMonitoring)["monitoring"]) {
		t.Fatalf("monitoring = %v, want %v", merged["monitoring"], parseConfig(t, storedMonitoring)["monitoring"])
	}
	if !reflect.DeepEqual(merged["service"], map[string]any{"name": "web", "image": "nginx:alpine"}) {
		t.Fatalf("service = %v", merged["service"])
	}

	// 快照本身是 JSON：同样成立
	jsonSnapshot := `{"service":{"name":"web","image":"nginx:alpine"},"monitoring":{"enabled":true,"portChecks":[{"port":"8080","interval":"10s"}]}}`
	got = PreserveMonitoring(incoming, jsonSnapshot)
	if !json.Valid([]byte(got)) {
		t.Fatalf("merged config is not valid JSON: %s", got)
	}
	if mon := parseConfig(t, got)["monitoring"]; !reflect.DeepEqual(mon, parseConfig(t, jsonSnapshot)["monitoring"]) {
		t.Fatalf("monitoring = %v", mon)
	}

	// JSON 里已经带了同样的块：原样返回
	if got := PreserveMonitoring(jsonSnapshot, jsonSnapshot); got != jsonSnapshot {
		t.Fatalf("config with an identical monitoring block must be returned unchanged, got %s", got)
	}
	// JSON 根不是对象：不是配置体，原样返回
	if got := PreserveMonitoring(`["not","a","config"]`, snapshotWithMonitoring); got != `["not","a","config"]` {
		t.Fatalf("non-object JSON must be handed back as is, got %s", got)
	}
}

func TestMonitoringMentioned(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"monitoring: {}\n", false},
		{"monitoring:\n", false},
		{"monitoring:\n  enabled:\n", false}, // null 值不算表态
		{"monitoring:\n  portChecks: []\n", false},
		{"monitoring:\n  enabled: false\n", true},
		{"monitoring:\n  enabled: true\n", true},
		{"monitoring:\n  portChecks:\n    - port: \"8080\"\n", true},
		{"monitoring:\n  logChecks: []\n  resourceThresholds:\n    - {metric: cpu, threshold: 80}\n", true},
	}
	for _, c := range cases {
		_, block := configMonitoring("service:\n  name: web\n" + c.text)
		if block == nil {
			t.Fatalf("monitoring block not found in %q", c.text)
		}
		if got := monitoringMentioned(block); got != c.want {
			t.Errorf("monitoringMentioned(%q) = %v, want %v", c.text, got, c.want)
		}
	}
	if monitoringMentioned(nil) {
		t.Error("nil block must not count as mentioned")
	}
}

// TestSnapshotMethodsPreserveMonitoring Service 层：收编与编辑保存共用同一条
// 保留逻辑；没有原快照时 incoming 原样落盘。
func TestSnapshotMethodsPreserveMonitoring(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "svcconfig-test"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	svc := New(st)
	if err := st.PutServiceConfig("dev", "web", snapshotWithMonitoring); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	before, err := svc.ServiceConfig("dev", "web")
	if err != nil || before == nil {
		t.Fatalf("seed snapshot read: %v %+v", err, before)
	}
	storedMon := parseConfig(t, storedMonitoring)["monitoring"]

	prev, err := svc.AdoptServiceConfig("dev", "web", liveReverse)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if !prev.Equal(before.UpdatedAt) {
		t.Fatalf("adopt returned prev = %v, want the previous snapshot time %v", prev, before.UpdatedAt)
	}
	sc, _ := svc.ServiceConfig("dev", "web")
	adopted := parseConfig(t, sc.Config)
	if !reflect.DeepEqual(adopted["service"], parseConfig(t, liveService)["service"]) {
		t.Fatalf("adopt must take the live service block:\n%s", sc.Config)
	}
	if !reflect.DeepEqual(adopted["monitoring"], storedMon) {
		t.Fatalf("adopt wiped the snapshot's monitoring block:\n%s", sc.Config)
	}

	if err := svc.SaveServiceConfigPreservingMonitoring("dev", "web", liveReverse); err != nil {
		t.Fatalf("save: %v", err)
	}
	sc, _ = svc.ServiceConfig("dev", "web")
	if !reflect.DeepEqual(parseConfig(t, sc.Config)["monitoring"], storedMon) {
		t.Fatalf("update save wiped the snapshot's monitoring block:\n%s", sc.Config)
	}

	// 此前无快照：返回零值时间，incoming 原样落盘
	prev, err = svc.AdoptServiceConfig("dev", "fresh", liveReverse)
	if err != nil || !prev.IsZero() {
		t.Fatalf("adopt without a previous snapshot = %v, %v; want zero time, nil", prev, err)
	}
	sc, _ = svc.ServiceConfig("dev", "fresh")
	if sc == nil || sc.Config != liveReverse {
		t.Fatalf("adopt without a previous snapshot must store the incoming text as is: %+v", sc)
	}
}

func TestConfigMentionsMonitoring(t *testing.T) {
	cases := map[string]bool{
		"service:\n  name: web\n": false,
		liveReverse:               false,
		"service:\n  name: web\nmonitoring:\n  enabled: false\n":    true,
		liveService + storedMonitoring:                              true,
		`{"service":{"name":"web"},"monitoring":{"enabled":false}}`: true,
		`{"service":{"name":"web"},"monitoring":{}}`:                false,
		"service: [unclosed":                                        false,
	}
	for text, want := range cases {
		if got := ConfigMentionsMonitoring(text); got != want {
			t.Errorf("ConfigMentionsMonitoring(%q) = %v, want %v", text, got, want)
		}
	}
}

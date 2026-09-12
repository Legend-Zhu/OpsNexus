package orchestrator

import (
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// diffLive helper: translate a config and reverse it back through the live
// spec (the exact path the DiffConfig RPC takes).
func diffLive(t *testing.T, cfg *config.Config) *config.Config {
	t.Helper()
	spec, err := Translate(cfg)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	live, err := ReverseTranslate(docker.Service{ID: "svc1", Spec: spec})
	if err != nil {
		t.Fatalf("reverse: %v", err)
	}
	return live
}

// TestDiffConfigsNoDrift: defaults-applied page config vs the live reverse of
// its own spec must diff clean — engine-side defaults are not drift.
func TestDiffConfigsNoDrift(t *testing.T) {
	cfg := richServiceConfig("web", "10.0.0.1:6060/app:1.2.8")
	cfg.ApplyDefaults()
	if res := DiffConfigs(cfg, diffLive(t, cfg)); res.Drifted {
		t.Fatalf("want no drift, got: %+v", res.Entries)
	}
}

// TestDiffConfigsHostsDrift 验收标准 4：绕过控制台的 --host-add 在 diff 中可见；
// adopt（stored 换成 live）后 diff 清零。
func TestDiffConfigsHostsDrift(t *testing.T) {
	mk := func() *config.Config {
		cfg := richServiceConfig("third-auth", "third-auth:1")
		cfg.Service.Hosts = nil // 存量：无 hosts
		cfg.ApplyDefaults()
		return cfg
	}
	stored := mk()
	live := mk()
	live.Service.Hosts = []string{"openplatform.nxnzt.cn:172.31.121.45"} // 应急 --host-add

	res := DiffConfigs(stored, live)
	if !res.Drifted {
		t.Fatal("want drifted=true for live-only hosts")
	}
	found := false
	for _, e := range res.Entries {
		if e.Path == "service.hosts" && e.Stored == "(absent)" && e.Live != "(absent)" {
			found = true
		}
	}
	if !found {
		t.Fatalf("want service.hosts entry, got: %+v", res.Entries)
	}

	if res2 := DiffConfigs(live, live); res2.Drifted {
		t.Fatalf("adopt should clear the diff, got: %+v", res2.Entries)
	}
}

// TestDiffConfigsScalarDrift 镜像 tag 变化按标量差异报告。
func TestDiffConfigsScalarDrift(t *testing.T) {
	stored := richServiceConfig("web", "app:1")
	stored.ApplyDefaults()
	live := richServiceConfig("web", "app:2")
	live.ApplyDefaults()
	res := DiffConfigs(stored, live)
	if !res.Drifted {
		t.Fatal("want drift for image change")
	}
	if len(res.Entries) != 1 || res.Entries[0].Path != "service.image" {
		t.Fatalf("want exactly service.image, got: %+v", res.Entries)
	}
}

// TestDiffConfigsElementDrift 列表单元素变化精确到下标（hosts 尾部被删）。
func TestDiffConfigsElementDrift(t *testing.T) {
	stored := richServiceConfig("web", "app:1") // rich 配置自带 2 条 hosts
	stored.ApplyDefaults()
	live := richServiceConfig("web", "app:1")
	live.Service.Hosts = live.Service.Hosts[:1]
	live.ApplyDefaults()

	res := DiffConfigs(stored, live)
	if !res.Drifted {
		t.Fatal("want drift")
	}
	for _, e := range res.Entries {
		if e.Path != "service.hosts[1..]" {
			t.Fatalf("want service.hosts[1..], got: %+v", e)
		}
	}
}

// TestDiffConfigsUnitSpellingNoDrift 同值异写的单位/时长不得报漂移：配置库写
// "1024M"/"256M"/"60s"，引擎存储形态反解回来是 "1Gi"/"256Mi"/"1m0s"。两者语义
// 相同（parseMemory 的 M 按 1024² 算），diff 必须清零——否则 nxyj 这类集群几乎
// 每个服务都显示假漂移，真漂移被淹没，"收编"还会把配置改写成另一种单位写法。
func TestDiffConfigsUnitSpellingNoDrift(t *testing.T) {
	stored := richServiceConfig("web", "app:1")
	stored.Service.Healthcheck = &config.Healthcheck{Test: []string{"CMD", "true"}, StartPeriod: "60s"}
	stored.Service.Resources = &config.Resources{
		Limits:       &config.ResourceQuantities{Memory: "1024M"},
		Reservations: &config.ResourceQuantities{Memory: "256M"},
	}
	stored.ApplyDefaults()

	live := richServiceConfig("web", "app:1")
	live.Service.Healthcheck = &config.Healthcheck{Test: []string{"CMD", "true"}, StartPeriod: "1m0s"}
	live.Service.Resources = &config.Resources{
		Limits:       &config.ResourceQuantities{Memory: "1Gi"},
		Reservations: &config.ResourceQuantities{Memory: "256Mi"},
	}
	live.ApplyDefaults()

	if res := DiffConfigs(stored, live); res.Drifted {
		t.Fatalf("unit/duration synonyms must not drift, got: %+v", res.Entries)
	}
}

// TestDiffConfigsMonitoringNoDrift monitoring 只存配置库、引擎 spec 不含它，
// 不是 spec 漂移，不应出现。
func TestDiffConfigsMonitoringNoDrift(t *testing.T) {
	stored := richServiceConfig("web", "app:1")
	stored.Monitoring = config.Monitoring{Enabled: true}
	stored.ApplyDefaults()
	live := diffLive(t, richServiceConfig("web", "app:1"))
	live.Monitoring = config.Monitoring{}
	if res := DiffConfigs(stored, live); res.Drifted {
		t.Fatalf("monitoring block is not spec drift, got: %+v", res.Entries)
	}
}

// TestDiffConfigsUpdateOrderDefaultNoDrift xxl-job-admin 实测：配置库的 update
// 块没写 order（引擎默认 stop-first），反解回来带 order="stop-first"。默认值必须
// 在平移时显式物化，否则显示假漂移，且保存会因判等不等而多滚一次。
func TestDiffConfigsUpdateOrderDefaultNoDrift(t *testing.T) {
	stored := richServiceConfig("web", "app:1")
	stored.Service.Update = &config.UpdateConfig{Parallelism: 1, FailureAction: "pause"} // 无 Order
	stored.ApplyDefaults()

	spec, err := Translate(stored)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if spec.UpdateConfig == nil || spec.UpdateConfig.Order != "stop-first" {
		t.Fatalf("update.order default must be materialized, got %+v", spec.UpdateConfig)
	}
	live, err := ReverseTranslate(docker.Service{ID: "svc1", Spec: spec})
	if err != nil {
		t.Fatalf("reverse: %v", err)
	}
	if res := DiffConfigs(stored, live); res.Drifted {
		t.Fatalf("engine-default update.order must not drift, got: %+v", res.Entries)
	}
}

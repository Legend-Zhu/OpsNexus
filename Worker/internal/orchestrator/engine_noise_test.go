package orchestrator

import (
	"reflect"
	"testing"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// TestNoOpGuardEngineNoise 模拟引擎落库后的 spec 形态（stack 部署遗留的空壳
// 字段）：DNSConfig:{} 、Privileges:{null,null,false}、显式 StopGracePeriod
// 10s。这些壳与配置语义无关——反解+平移+归一化后必须与配置平移结果相等，
// 否则控制台"保存不改内容"会把 azbx/nxyj 这类服务滚一遍。
func TestNoOpGuardEngineNoise(t *testing.T) {
	cfg := richServiceConfig("web", "app:1")
	cfg.Service.DNS = nil
	cfg.Service.SecurityOpt = nil
	cfg.Service.Capabilities = nil
	cfg.Service.StopGracePeriod = "" // 配置走引擎默认（10s），不显式设置
	cfg.ApplyDefaults()

	spec, err := Translate(cfg)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	live := docker.Service{ID: "svc1", Spec: spec}
	cs := &live.Spec.TaskTemplate.ContainerSpec
	cs.DNSConfig = &docker.DNSConfig{} // 引擎壳：空 DNS 配置
	cs.Privileges = &docker.Privileges{}
	grace := (10 * time.Second).Nanoseconds()
	cs.StopGracePeriod = &grace // 引擎显式化的默认停机宽限

	back, err := ReverseTranslate(live)
	if err != nil {
		t.Fatalf("reverse: %v", err)
	}
	if back.Service.DNS != nil {
		t.Errorf("empty DNSConfig must reverse to unset dns, got %+v", back.Service.DNS)
	}
	if back.Service.StopGracePeriod != "" {
		t.Errorf("engine-default 10s grace must reverse to unset, got %q", back.Service.StopGracePeriod)
	}

	specLive, err := Translate(back)
	if err != nil {
		t.Fatalf("re-translate: %v", err)
	}
	// 与 no-op 守卫同构：比较 translate(reverse(live)) 与 translate(配置)，
	// 而非与带引擎噪声的原始 live spec 比较。
	if !reflect.DeepEqual(normalizeSpec(specLive), normalizeSpec(spec)) {
		t.Fatalf("no-op guard would roll the service:\nlive=%+v\ncfg =%+v",
			normalizeSpec(specLive), normalizeSpec(spec))
	}
}

// TestReverseNetworksAliases 网络别名往返：带别名的网络在反解/平移后保留。
func TestReverseNetworksAliases(t *testing.T) {
	cfg := richServiceConfig("web", "app:1")
	cfg.ApplyDefaults()
	live := diffLive(t, cfg) // translate→reverse
	if len(live.Service.Networks) != 2 {
		t.Fatalf("networks = %+v", live.Service.Networks)
	}
	var aliased *config.NetworkAttachment
	for i := range live.Service.Networks {
		if live.Service.Networks[i].Network == "opsguard_default" {
			aliased = &live.Service.Networks[i]
		}
	}
	if aliased == nil || len(aliased.Aliases) != 1 || aliased.Aliases[0] != "worker" {
		t.Fatalf("aliases lost in reverse: %+v", live.Service.Networks)
	}
}

// TestReversePlatforms placement.platforms 往返。
func TestReversePlatforms(t *testing.T) {
	cfg := richServiceConfig("web", "app:1")
	cfg.ApplyDefaults()
	live := diffLive(t, cfg)
	if live.Service.Placement == nil || len(live.Service.Placement.Platforms) != 1 ||
		live.Service.Placement.Platforms[0].Architecture != "amd64" || live.Service.Placement.Platforms[0].OS != "linux" {
		t.Fatalf("platforms lost in reverse: %+v", live.Service.Placement)
	}
}

// TestStripImageDigest 引擎钉的 digest 在反解时摘除（no-op/diff 稳定）。
func TestStripImageDigest(t *testing.T) {
	for in, want := range map[string]string{
		"10.60.185.66:6060/library/opsguard-worker:1.2.9@sha256:cfda66": "10.60.185.66:6060/library/opsguard-worker:1.2.9",
		"opsguard-worker:1.2.9":                                         "opsguard-worker:1.2.9",
		"reg.example/app@sha256:abc":                                    "reg.example/app@sha256:abc", // 无 tag：保留
	} {
		if got := stripImageDigest(in); got != want {
			t.Errorf("stripImageDigest(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestReverseImageDigestPinned 钉 digest 的 live 反解后与 tag 形式配置等价。
func TestReverseImageDigestPinned(t *testing.T) {
	cfg := richServiceConfig("web", "reg.local/app:1.2")
	cfg.ApplyDefaults()
	spec, err := Translate(cfg)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	live := docker.Service{ID: "s", Spec: spec}
	live.Spec.TaskTemplate.ContainerSpec.Image = "reg.local/app:1.2@sha256:deadbeef"

	back, err := ReverseTranslate(live)
	if err != nil {
		t.Fatalf("reverse: %v", err)
	}
	if back.Service.Image != "reg.local/app:1.2" {
		t.Fatalf("digest not stripped: %q", back.Service.Image)
	}
	spec2, err := Translate(back)
	if err != nil {
		t.Fatalf("re-translate: %v", err)
	}
	live.Spec.TaskTemplate.ContainerSpec.Image = "reg.local/app:1.2"
	if !reflect.DeepEqual(normalizeSpec(spec2), normalizeSpec(live.Spec)) {
		t.Fatal("tag-only config vs digest-pinned live must compare equal")
	}
}

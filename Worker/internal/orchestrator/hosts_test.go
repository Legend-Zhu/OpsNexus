package orchestrator

import (
	"reflect"
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// TestEngineHostEntries 平移方向：用户友好的 "hostname:IP"（docker CLI
// --host-add 的输入形式）必须转成引擎存储的 "IP hostname" /etc/hosts 行形式；
// 已经是引擎形式（adopt 来的线上 spec）的原样透传。
func TestEngineHostEntries(t *testing.T) {
	got := engineHostEntries([]string{
		"openplatform.nxnzt.cn:172.31.121.45", // 冒号形式 → 转换
		"172.31.121.45 openplatform.nxnzt.cn", // 引擎形式 → 透传
		"xc-web.nxnzt.cn:10.60.187.26",
	})
	want := []string{
		"172.31.121.45 openplatform.nxnzt.cn",
		"172.31.121.45 openplatform.nxnzt.cn",
		"10.60.187.26 xc-web.nxnzt.cn",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("engineHostEntries:\n got=%v\nwant=%v", got, want)
	}
	if engineHostEntries(nil) != nil {
		t.Fatal("nil input must stay nil")
	}
	// 非法条目（校验层会拦）原样透传，不做半吊子转换。
	if got := engineHostEntries([]string{"not-a-host-entry"}); got[0] != "not-a-host-entry" {
		t.Fatalf("invalid entry must pass through, got %q", got[0])
	}
}

// TestNoOpGuardHostsEngineForm 收编往返：线上 spec 的 hosts 是引擎存储形式
// （portal third-auth 实测，--host-add 冒号输入落库为空格形式），反解原样
// 带回配置、平移透传回去，no-op 守卫必须判定相等——否则每次保存都会把
// third-auth/account-sync 滚一遍（hosts 零接触红线）。
func TestNoOpGuardHostsEngineForm(t *testing.T) {
	spec, err := Translate(richServiceConfig("auth", "auth:1"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	live := docker.Service{ID: "svc1", Spec: spec}
	live.Spec.TaskTemplate.ContainerSpec.Hosts = []string{
		"172.31.121.45 openplatform.nxnzt.cn",
		"10.60.187.26 xc-web.nxnzt.cn",
	}

	back, err := ReverseTranslate(live)
	if err != nil {
		t.Fatalf("reverse: %v", err)
	}
	if !reflect.DeepEqual(back.Service.Hosts, live.Spec.TaskTemplate.ContainerSpec.Hosts) {
		t.Fatalf("reverse must carry hosts verbatim:\n got=%v\nwant=%v",
			back.Service.Hosts, live.Spec.TaskTemplate.ContainerSpec.Hosts)
	}
	if err := back.Validate(); err != nil {
		t.Fatalf("engine-form hosts must validate: %v", err)
	}

	specLive, err := Translate(back)
	if err != nil {
		t.Fatalf("re-translate: %v", err)
	}
	if !reflect.DeepEqual(normalizeSpec(specLive), normalizeSpec(live.Spec)) {
		t.Fatalf("no-op guard would roll the service:\nlive=%+v\ncfg =%+v",
			normalizeSpec(live.Spec), normalizeSpec(specLive))
	}
}

// TestTranslateHostsColonForm 用户按文档写冒号形式时，平移必须落成引擎形式
// （与 docker CLI --host-add 的端到端行为一致）。
func TestTranslateHostsColonForm(t *testing.T) {
	cfg := richServiceConfig("auth", "auth:1")
	cfg.Service.Hosts = []string{"openplatform.nxnzt.cn:172.31.121.45"}
	cfg.ApplyDefaults()
	spec, err := Translate(cfg)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	want := []string{"172.31.121.45 openplatform.nxnzt.cn"}
	if !reflect.DeepEqual(spec.TaskTemplate.ContainerSpec.Hosts, want) {
		t.Fatalf("colon form must convert to engine form:\n got=%v\nwant=%v",
			spec.TaskTemplate.ContainerSpec.Hosts, want)
	}
}

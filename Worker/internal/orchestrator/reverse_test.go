package orchestrator

import (
	"reflect"
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// richServiceConfig covers every field the schema models, so the round-trip
// test exercises the full Translate ↔ ReverseTranslate surface.
func richServiceConfig(name, image string) *config.Config {
	reps := uint64(3)
	r2 := uint64(2)
	return &config.Config{
		Service: config.Service{
			Name:     name,
			Image:    image,
			Hostname: "{{.Node.Hostname}}",
			Env:      []string{"A=1", "B=2"},
			Command:  []string{"/app"},
			Args:     []string{"--port=8080", "-v"},
			Workdir:  "/work",
			User:     "1000:1000",
			Labels:   map[string]string{"app": "demo", "category": "business"},
			Networks: []config.NetworkAttachment{
				{Network: "net-a"},
				{Network: "opsguard_default", Aliases: []string{"worker"}},
			},
			Ports: []config.PortConfig{
				{Published: 8080, Target: 80, Protocol: "tcp", Mode: "ingress"},
				{Published: 9090, Target: 90, Protocol: "udp", Mode: "host"},
			},
			Mounts: []config.MountConfig{
				{Type: "bind", Source: "/srv/data", Target: "/data", ReadOnly: true},
				{Type: "volume", Source: "cache", Target: "/cache"},
			},
			// 引擎存储形式：--host-add 冒号输入落库为 "IP hostname"（portal 实测），
			// 平移对它原样透传，反解-平移往返保持 no-op。
			Hosts:           []string{"172.31.121.45 openplatform.nxnzt.cn", "10.0.0.9 intranet.corp"},
			DNS:             &config.DNSConfig{Nameservers: []string{"59.255.61.160"}, Search: []string{"nxnzt.cn"}, Options: []string{"ndots:2"}},
			StopGracePeriod: "45s",
			StopSignal:      "SIGINT",
			ReadOnly:        true,
			Capabilities:    &config.Capabilities{Add: []string{"NET_ADMIN"}, Drop: []string{"ALL"}},
			Secrets: []config.SecretBinding{
				{Name: "tok"},
				{Name: "tls-cert", Target: "tls.pem", UID: "1000", GID: "1000", Mode: 0o400},
			},
			Configs: []config.SecretBinding{{Name: "appconf"}},
			Resources: &config.Resources{
				Limits:       &config.ResourceQuantities{CPU: "500m", Memory: "256Mi"},
				Reservations: &config.ResourceQuantities{CPU: "1000m", Memory: "1Gi"},
			},
			Healthcheck: &config.Healthcheck{
				Test: []string{"CMD-SHELL", "curl -f http://localhost/health"}, Interval: "30s",
				Timeout: "5s", Retries: 3, StartPeriod: "10s",
			},
			Placement: &config.Placement{
				Constraints: []string{"node.role == worker"},
				Preferences: []config.Preference{{Spread: "node.labels.zone"}},
				Platforms:   []config.Platform{{Architecture: "amd64", OS: "linux"}},
			},
			Update: &config.UpdateConfig{
				Parallelism: r2, Delay: "10s", FailureAction: "pause",
				Monitor: "1m0s", MaxFailureRatio: 0.5, Order: "start-first",
			},
			Rollback:    &config.UpdateConfig{Parallelism: 1, FailureAction: "pause"},
			Restart:     &config.RestartPolicy{Condition: "on-failure", Delay: "5s", MaxAttempts: 3, Window: "1m0s"},
			LogDriver:   &config.LogDriver{Name: "json-file", Options: map[string]string{"max-size": "10m"}},
			SecurityOpt: []string{"seccomp=unconfined"},
			PidMode:     "host",
			Replicas:    &reps,
		},
	}
}

// TestReverseTranslateRoundTrip: Translate → ReverseTranslate → Translate
// must be a fixed point — the no-op guard and the edit prefill both rely on
// ReverseTranslate(live) reproducing a spec equal to the live one.
func TestReverseTranslateRoundTrip(t *testing.T) {
	cfg := richServiceConfig("web", "10.0.0.1:6060/app:1.2.8")
	cfg.ApplyDefaults()
	spec, err := Translate(cfg)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	live := docker.Service{ID: "svc1", Spec: spec}

	back, rerr := ReverseTranslate(live)
	if rerr != nil {
		t.Fatalf("reverse: %v", rerr)
	}
	spec2, terr := Translate(back)
	if terr != nil {
		t.Fatalf("re-translate: %v", terr)
	}
	if !reflect.DeepEqual(spec, spec2) {
		t.Fatalf("round trip not stable:\nwant %+v\n got %+v", spec, spec2)
	}
}

// TestReverseTranslateGlobal 反解 global 模式。
func TestReverseTranslateGlobal(t *testing.T) {
	cfg := &config.Config{Service: config.Service{Name: "worker", Image: "w:1", Mode: "global"}}
	cfg.ApplyDefaults()
	spec, _ := Translate(cfg)
	back, err := ReverseTranslate(docker.Service{ID: "s", Spec: spec})
	if err != nil {
		t.Fatalf("reverse: %v", err)
	}
	if back.Service.Mode != "global" {
		t.Errorf("mode = %q, want global", back.Service.Mode)
	}
}

// TestReverseTranslateNoImage 空 image（异常 spec）显式报错，调用方回退快照。
func TestReverseTranslateNoImage(t *testing.T) {
	if _, err := ReverseTranslate(docker.Service{Spec: docker.ServiceSpec{Name: "x"}}); err == nil {
		t.Fatal("want error for spec without image")
	}
}

// TestFormatQuantities 数量往返：formatter 输出必须能被 parser 还原成原值。
func TestFormatQuantities(t *testing.T) {
	for _, tc := range []struct {
		nano    int64
		wantCPU string
		bytes   int64
		wantMem string
	}{
		{500000000, "500m", 268435456, "256Mi"},
		{1000000000, "1000m", 1073741824, "1Gi"},
		{2500000000, "2500m", 1024, "1Ki"},
		{123456789, "0.123456789", 777, "777"},
	} {
		if got := formatCPU(tc.nano); got != tc.wantCPU {
			t.Errorf("formatCPU(%d) = %q, want %q", tc.nano, got, tc.wantCPU)
		}
		if back, err := config.ParseCPU(tc.wantCPU); err != nil || back != tc.nano {
			t.Errorf("ParseCPU(%q) = %d, %v; want %d", tc.wantCPU, back, err, tc.nano)
		}
		if got := formatMemory(tc.bytes); got != tc.wantMem {
			t.Errorf("formatMemory(%d) = %q, want %q", tc.bytes, got, tc.wantMem)
		}
		if back, err := config.ParseMemory(tc.wantMem); err != nil || back != tc.bytes {
			t.Errorf("ParseMemory(%q) = %d, %v; want %d", tc.wantMem, back, err, tc.bytes)
		}
	}
}

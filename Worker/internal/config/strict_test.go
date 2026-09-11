package config

import (
	"strings"
	"testing"
)

// TestLoadBytesStrictUnknownField: a typo'd or unsupported field must be a
// hard error listing the offender AND the supported fields (defect 2 closure;
// the K8s→Swarm migration lost pod dnsConfig through silent ignorance).
func TestLoadBytesStrictUnknownField(t *testing.T) {
	yml := `
service:
  name: web
  image: nginx:1
  hostAliases:            # K8s 旧名，契约不支持
    - "a.example:1.2.3.4"
  dnsConfig:              # 拼错，应为 dns
    nameservers: ["1.1.1.1"]
`
	_, err := LoadBytes("deploy.yaml", []byte(yml))
	if err == nil {
		t.Fatal("want error for unknown fields, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"dnsConfig", "hostAliases", "supported Service fields", "hosts", "dns"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error should mention %q, got:\n%s", want, msg)
		}
	}
}

func TestLoadBytesStrictNestedUnknownField(t *testing.T) {
	yml := `
service:
  name: web
  image: nginx:1
  dns:
    nameserver: ["1.1.1.1"]   # 拼错，应为 nameservers
`
	_, err := LoadBytes("deploy.yaml", []byte(yml))
	if err == nil {
		t.Fatal("want error for unknown nested field, got nil")
	}
	if !strings.Contains(err.Error(), "nameserver") || !strings.Contains(err.Error(), "DNSConfig") {
		t.Errorf("error should name the field and type, got:\n%s", err)
	}
}

// TestLoadBytesJSONStrict 同样约束 JSON 配置体。
func TestLoadBytesJSONStrict(t *testing.T) {
	js := `{"service":{"name":"web","image":"nginx:1","hostAliases":["a:1.2.3.4"]}}`
	_, err := LoadBytes("deploy.json", []byte(js))
	if err == nil {
		t.Fatal("want error for unknown json field, got nil")
	}
	if !strings.Contains(err.Error(), "hostAliases") {
		t.Errorf("error should mention hostAliases, got: %s", err)
	}
}

// TestLoadBytesNewContractFields P0-1/P0-2/P1-5/P1-6 新字段的解析与默认值。
func TestLoadBytesNewContractFields(t *testing.T) {
	yml := `
service:
  name: third-auth
  image: third-auth:1
  hosts:
    - "openplatform.nxnzt.cn:172.31.121.45"
  dns:
    nameservers: ["59.255.61.160"]
    options: ["ndots:2"]
  stopGracePeriod: 60s
  stopSignal: SIGTERM
  readOnly: true
  capabilities:
    add: ["NET_ADMIN"]
    drop: ["ALL"]
  secrets:
    - registry-auth
    - { name: tls-cert, target: cert.pem, uid: "1000", gid: "1000", mode: 256 }
monitoring:
  postDeployChecks:
    - url: "https://xc-web.nxnzt.cn:10443"
      expectedStatus: [200]
      timeout: 8s
`
	cfg, err := LoadBytes("deploy.yaml", []byte(yml))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := cfg.Service
	if len(s.Hosts) != 1 || s.Hosts[0] != "openplatform.nxnzt.cn:172.31.121.45" {
		t.Errorf("hosts = %v", s.Hosts)
	}
	if s.DNS == nil || len(s.DNS.Nameservers) != 1 || s.DNS.Nameservers[0] != "59.255.61.160" {
		t.Errorf("dns = %+v", s.DNS)
	}
	if s.StopGracePeriod != "60s" || s.StopSignal != "SIGTERM" || !s.ReadOnly {
		t.Errorf("stop/readOnly = %q %q %v", s.StopGracePeriod, s.StopSignal, s.ReadOnly)
	}
	if s.Capabilities == nil || len(s.Capabilities.Add) != 1 || s.Capabilities.Add[0] != "NET_ADMIN" {
		t.Errorf("capabilities = %+v", s.Capabilities)
	}
	if len(s.Secrets) != 2 {
		t.Fatalf("secrets = %+v", s.Secrets)
	}
	if s.Secrets[0].Name != "registry-auth" || !s.Secrets[0].plain() {
		t.Errorf("plain secret binding = %+v", s.Secrets[0])
	}
	if s.Secrets[1].Name != "tls-cert" || s.Secrets[1].Target != "cert.pem" || s.Secrets[1].UID != "1000" || s.Secrets[1].Mode != 256 {
		t.Errorf("refined secret binding = %+v", s.Secrets[1])
	}
	if len(cfg.Monitoring.PostDeployChecks) != 1 || cfg.Monitoring.PostDeployChecks[0].URL != "https://xc-web.nxnzt.cn:10443" {
		t.Errorf("postDeployChecks = %+v", cfg.Monitoring.PostDeployChecks)
	}
}

// TestSecretBindingYAMLStringRoundTrip: plain string shorthand must marshal
// back to a plain string (stable diff/adopt output).
func TestSecretBindingYAMLStringRoundTrip(t *testing.T) {
	yml := `
service:
  name: web
  image: nginx:1
  secrets: [registry-auth]
  configs:
    - nginx-conf
`
	cfg, err := LoadBytes("deploy.yaml", []byte(yml))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Service.Secrets[0].Name != "registry-auth" || !cfg.Service.Secrets[0].plain() {
		t.Fatalf("secrets = %+v", cfg.Service.Secrets)
	}
}

// TestValidateHostsFormat hosts 格式错误要报出来。
func TestValidateHostsFormat(t *testing.T) {
	yml := `
service:
  name: web
  image: nginx:1
  hosts: ["not-an-entry", "ok.host:10.0.0.1"]
`
	_, err := LoadBytes("deploy.yaml", []byte(yml))
	if err == nil || !strings.Contains(err.Error(), "hosts[0]") {
		t.Fatalf("want hosts[0] format error, got: %v", err)
	}
}

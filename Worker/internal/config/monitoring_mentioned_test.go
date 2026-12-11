package config

import "testing"

// TestMonitoringMentioned 「提及 monitoring」的判定：有任何检查项，或显式写了
// enabled 键（enabled: false 也是明确表态）；缺块、空块、null、空列表都算未提及。
// YAML 与 JSON 两种载体的口径必须一致。
func TestMonitoringMentioned(t *testing.T) {
	const svcYAML = "service:\n  name: web\n  image: nginx:alpine\n"
	const svcJSON = `{"service":{"name":"web","image":"nginx:alpine"}}`
	cases := []struct {
		name string
		file string
		body string
		want bool
	}{
		{"yaml absent", "deploy.yaml", svcYAML, false},
		{"yaml empty block", "deploy.yaml", svcYAML + "monitoring: {}\n", false},
		{"yaml null block", "deploy.yaml", svcYAML + "monitoring:\n", false},
		{"yaml empty lists", "deploy.yaml", svcYAML + "monitoring:\n  portChecks: []\n  httpChecks: []\n", false},
		{"yaml enabled false", "deploy.yaml", svcYAML + "monitoring:\n  enabled: false\n", true},
		{"yaml enabled true", "deploy.yaml", svcYAML + "monitoring:\n  enabled: true\n", true},
		{"yaml checks without enabled", "deploy.yaml", svcYAML + "monitoring:\n  portChecks:\n    - port: \"8080\"\n", true},
		{"json absent", "deploy.json", svcJSON, false},
		{"json empty block", "deploy.json", `{"service":{"name":"web","image":"nginx:alpine"},"monitoring":{}}`, false},
		{"json enabled false", "deploy.json", `{"service":{"name":"web","image":"nginx:alpine"},"monitoring":{"enabled":false}}`, true},
		{"json enabled true", "deploy.json", `{"service":{"name":"web","image":"nginx:alpine"},"monitoring":{"enabled":true}}`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := LoadBytes(c.file, []byte(c.body))
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if got := cfg.MonitoringMentioned(); got != c.want {
				t.Fatalf("MonitoringMentioned() = %v, want %v", got, c.want)
			}
		})
	}

	// 代码内直接构造的配置（反解结果、测试夹具）没有「显式键」信息，只看内容。
	if (&Config{}).MonitoringMentioned() {
		t.Fatal("zero config must not mention monitoring")
	}
	if (*Config)(nil).MonitoringMentioned() {
		t.Fatal("nil config must not mention monitoring")
	}
	withChecks := &Config{Monitoring: Monitoring{PortChecks: []PortCheck{{Port: "8080"}}}}
	if !withChecks.MonitoringMentioned() {
		t.Fatal("config with checks must mention monitoring")
	}
}

// TestLoadBytesStaysStrictOutsideMonitoring 探测 enabled 键的第二次宽松解析
// 不得削弱主解析的严格性：未知字段（含告警规则旧版下发的小写键）仍然报错。
func TestLoadBytesStaysStrictOutsideMonitoring(t *testing.T) {
	for name, body := range map[string]string{
		"yaml": "service:\n  name: web\n  image: nginx:alpine\n  envv: [A=1]\n",
		"json": `{"service":{"name":"web","image":"nginx:alpine","envv":["A=1"]}}`,
	} {
		file := "deploy.yaml"
		if name == "json" {
			file = "deploy.json"
		}
		if _, err := LoadBytes(file, []byte(body)); err == nil {
			t.Errorf("%s: unknown service field must still be rejected", name)
		}
	}
	if _, err := LoadBytes("deploy.yaml", []byte("service:\n  name: web\n  image: nginx:alpine\nmonitoring:\n  enabled: false\n  portchecks: []\n")); err == nil {
		t.Error("yaml: unknown monitoring field must still be rejected")
	}
}

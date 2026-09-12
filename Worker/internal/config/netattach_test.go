package config

import "testing"

func TestNetworkAttachmentMappingParse(t *testing.T) {
	yml := `
service:
  name: web
  image: nginx:1
  networks:
    - network: opsguard_default
      aliases: [worker]
`
	cfg, err := LoadBytes("deploy.yaml", []byte(yml))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	ns := cfg.Service.Networks
	if len(ns) != 1 {
		t.Fatalf("networks = %+v (len %d)", ns, len(ns))
	}
	if ns[0].Network != "opsguard_default" || len(ns[0].Aliases) != 1 || ns[0].Aliases[0] != "worker" {
		t.Fatalf("attachment = %+v", ns[0])
	}
}

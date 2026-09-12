package orchestrator

import (
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
)

func TestTranslateNetworkAttachmentAliases(t *testing.T) {
	cfg, err := config.LoadBytes("deploy.yaml", []byte(`
service:
  name: web
  image: nginx:1
  networks:
    - network: opsguard_default
      aliases: [worker]
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cfg.ApplyDefaults()
	spec, err := Translate(cfg)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if len(spec.TaskTemplate.Networks) != 1 {
		t.Fatalf("TaskTemplate.Networks = %+v (len %d)", spec.TaskTemplate.Networks, len(spec.TaskTemplate.Networks))
	}
	if spec.TaskTemplate.Networks[0].Target != "opsguard_default" || len(spec.TaskTemplate.Networks[0].Aliases) != 1 {
		t.Fatalf("attachment = %+v", spec.TaskTemplate.Networks[0])
	}
}

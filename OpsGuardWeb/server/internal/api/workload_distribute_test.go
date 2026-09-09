package api

import (
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
)

// TestImageWithTag 覆盖 tag 滚动更新的引用换算：带 registry host 的引用只换
// tag 段（host:port 里的冒号不参与）；裸名补集群中继前缀；未配中继报错。
func TestImageWithTag(t *testing.T) {
	cases := []struct {
		name  string
		image string
		tag   string
		relay string
		want  string
	}{
		{"带 host:port 的引用换 tag", "10.0.0.1:6060/app:1.2.0", "1.2.8", "", "10.0.0.1:6060/app:1.2.8"},
		{"带路径 repo 的引用换 tag", "10.0.0.1:6060/library/app:1.2.0", "2.0", "", "10.0.0.1:6060/library/app:2.0"},
		{"原引用无 tag 追加", "10.0.0.1:6060/app", "1.0", "", "10.0.0.1:6060/app:1.0"},
		{"裸名补中继前缀", "opsguard-worker:1.2.7", "1.2.8", "10.60.171.232:6060", "10.60.171.232:6060/opsguard-worker:1.2.8"},
		{"裸名无 tag 补前缀追加 tag", "opsguard-worker", "1.2.8", "10.60.171.232:6060", "10.60.171.232:6060/opsguard-worker:1.2.8"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := imageWithTag(c.image, c.tag, c.relay)
			if err != nil {
				t.Fatalf("imageWithTag(%q, %q, %q): %v", c.image, c.tag, c.relay, err)
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}

	// 裸名 + 未配中继 → 显式报错（避免静默拉到 Docker Hub）
	if _, err := imageWithTag("opsguard-worker:1.2.7", "1.2.8", ""); err == nil {
		t.Error("bare name without relay: want error")
	}
	// 当前镜像为空 → 报错
	if _, err := imageWithTag("", "1.0", "10.0.0.1:6060"); err == nil {
		t.Error("empty current image: want error")
	}
}

// TestRelayAddrOf 覆盖中继端点取值：显式 relay_addr 优先；留空回退
// WorkerHTTPURL 的 host:port；两者都空返回空串。
func TestRelayAddrOf(t *testing.T) {
	if got := relayAddrOf(&store.Cluster{RelayAddr: "10.0.0.9:6060", WorkerHTTPURL: "http://10.0.0.1:8080"}); got != "10.0.0.9:6060" {
		t.Errorf("explicit relay_addr: got %q", got)
	}
	if got := relayAddrOf(&store.Cluster{WorkerHTTPURL: "http://10.60.171.232:6060"}); got != "10.60.171.232:6060" {
		t.Errorf("fallback to worker http host:port: got %q", got)
	}
	if got := relayAddrOf(&store.Cluster{WorkerHTTPURL: "http://10.60.171.232"}); got != "10.60.171.232" {
		t.Errorf("fallback without port keeps host: got %q", got)
	}
	if got := relayAddrOf(&store.Cluster{}); got != "" {
		t.Errorf("nothing configured: got %q, want empty", got)
	}
	if got := relayAddrOf(nil); got != "" {
		t.Errorf("nil cluster: got %q, want empty", got)
	}
}

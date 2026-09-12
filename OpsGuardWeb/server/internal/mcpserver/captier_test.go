// 集群能力档（P4）单元测试：档位解析 + 集群守卫矩阵 + 缺失/未知档的默认
// 语义。用真实 store + cluster.Service 构造 handler，走 GetStatic 读档。
package mcpserver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/cluster"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
)

func TestParseTier(t *testing.T) {
	cases := []struct {
		in   string
		want capTier
	}{
		{"off", tierOff},
		{"read", tierRead},
		{"write", tierWrite},
		{"exec", tierExec},
		{"", tierWrite},      // 未配置 = 默认 write
		{"bogus", tierWrite}, // 未知值 = 默认 write（向后兼容）
	}
	for _, c := range cases {
		if got := parseTier(c.in); got != c.want {
			t.Errorf("parseTier(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// newCapHandler 建一个挂真实 store 的 handler，并写入若干集群及其档位。
func newCapHandler(t *testing.T, tiers map[string]string) *Handler {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "cap-test"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	for name, tier := range tiers {
		c := &store.Cluster{Name: name, WorkerURL: name + ":9080"}
		if tier != "" {
			c.MCPAccess = &store.ClusterMCPAccess{Tier: tier}
		}
		if err := st.PutCluster(c); err != nil {
			t.Fatalf("put cluster %q: %v", name, err)
		}
	}
	return &Handler{deps: Deps{Clusters: cluster.New(st)}}
}

func TestClusterTier(t *testing.T) {
	h := newCapHandler(t, map[string]string{
		"prod":  "read",
		"stage": "exec",
		"plain": "", // 无 MCPAccess = 默认 write
	})

	for _, c := range []struct {
		cluster string
		want    capTier
	}{
		{"prod", tierRead},
		{"stage", tierExec},
		{"plain", tierWrite},
	} {
		got, err := h.clusterTier(c.cluster)
		if err != nil {
			t.Fatalf("clusterTier(%q): %v", c.cluster, err)
		}
		if got != c.want {
			t.Errorf("clusterTier(%q) = %d, want %d", c.cluster, got, c.want)
		}
	}

	// 不存在的集群：可解释错误、提示 cluster_list
	if _, err := h.clusterTier("nope"); err == nil || !strings.Contains(err.Error(), "cluster_list") {
		t.Fatalf("unknown cluster must error with cluster_list hint: %v", err)
	}
}

func TestClusterGuardMatrix(t *testing.T) {
	h := newCapHandler(t, map[string]string{
		"off":   "off",
		"read":  "read",
		"write": "write",
		"exec":  "exec",
	})

	// need=write：off/read 拒绝，write/exec 放行
	if err := h.clusterGuard("off", tierWrite, "service_deploy"); err == nil {
		t.Error("off cluster must reject write tool")
	}
	if err := h.clusterGuard("read", tierWrite, "service_deploy"); err == nil {
		t.Error("read cluster must reject write tool")
	} else if !strings.Contains(err.Error(), "MCP 能力") {
		t.Errorf("rejection must point at 集群详情 → MCP 能力: %v", err)
	}
	if err := h.clusterGuard("write", tierWrite, "service_deploy"); err != nil {
		t.Errorf("write cluster must allow write tool: %v", err)
	}
	if err := h.clusterGuard("exec", tierWrite, "service_deploy"); err != nil {
		t.Errorf("exec cluster must allow write tool: %v", err)
	}

	// need=exec：仅 exec 档放行，write 档被拒且文案含当前档位
	if err := h.clusterGuard("write", tierExec, "service_exec"); err == nil {
		t.Error("write cluster must reject exec tool")
	} else if !strings.Contains(err.Error(), `current: "write"`) {
		t.Errorf("exec rejection must state current tier: %v", err)
	}
	if err := h.clusterGuard("exec", tierExec, "service_exec"); err != nil {
		t.Errorf("exec cluster must allow exec tool: %v", err)
	}

	// need=read：仅 off 档拒绝
	if err := h.clusterGuard("off", tierRead, "node_list"); err == nil {
		t.Error("off cluster must reject read tool")
	}
	if err := h.clusterGuard("read", tierRead, "node_list"); err != nil {
		t.Errorf("read cluster must allow read tool: %v", err)
	}

	// 空 cluster：集群类工具必须报错
	if err := h.clusterGuard("", tierRead, "node_list"); err == nil {
		t.Error("empty cluster must be rejected")
	}
}

func TestReadClusterWrapper(t *testing.T) {
	h := newCapHandler(t, map[string]string{"off": "off", "live": "read"})

	type in struct {
		Cluster string
	}
	called := false
	fn := readCluster(h, "node_list",
		func(i in) string { return i.Cluster },
		func(_ context.Context, _ in) (string, error) { called = true; return "ok", nil })

	// off 档：包装器在调用业务函数前就拒绝
	ctx := context.Background()
	if _, _, err := fn(ctx, nil, in{Cluster: "off"}); err == nil {
		t.Error("off cluster read must be rejected")
	}
	if called {
		t.Error("business fn must not run when guard rejects")
	}

	// read 档：放行
	_, out, err := fn(ctx, nil, in{Cluster: "live"})
	if err != nil {
		t.Fatalf("read cluster should pass: %v", err)
	}
	if out != "ok" || !called {
		t.Fatalf("business fn should run and return ok, got %q called=%v", out, called)
	}
}

func TestMCPAccessValidate(t *testing.T) {
	if err := (&store.ClusterMCPAccess{Tier: "bogus"}).Validate(); err == nil {
		t.Error("bogus tier must fail validation")
	}
	for _, ok := range []string{"off", "read", "write", "exec"} {
		if err := (&store.ClusterMCPAccess{Tier: ok}).Validate(); err != nil {
			t.Errorf("tier %q should validate: %v", ok, err)
		}
	}
	if err := (*store.ClusterMCPAccess)(nil).Validate(); err != nil {
		t.Errorf("nil MCPAccess must validate (default): %v", err)
	}
}

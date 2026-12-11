package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/alertrule"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
)

// TestGuardToolTurnsPanicIntoError 工具 handler 里的 panic 必须变成该工具的错误，
// 不能冒泡到进程：1.2.54/1.2.55 上 alertrule_get 一次空指针就让整个管理端退出。
func TestGuardToolTurnsPanicIntoError(t *testing.T) {
	h := &Handler{log: testLogger()}
	req := &mcp.CallToolRequest{}

	guarded := guardTool[string, string](h, "boom", func(context.Context, *mcp.CallToolRequest, string) (*mcp.CallToolResult, string, error) {
		var p *store.AlertRule
		return &mcp.CallToolResult{}, (*p).Cluster, nil // nil deref, same shape as the incident
	})
	res, out, err := guarded(context.Background(), req, "x")
	if err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("a panicking tool must return an error naming the tool and the panic, got err=%v", err)
	}
	if res != nil || out != "" {
		t.Fatalf("a failed call must carry no result, got res=%v out=%q", res, out)
	}

	// 正常 handler 原样透传（含 CallToolResult 和错误）
	pass := guardTool[string, string](h, "fine", func(_ context.Context, _ *mcp.CallToolRequest, in string) (*mcp.CallToolResult, string, error) {
		if in == "bad" {
			return nil, "", context.Canceled
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "hi"}}}, "done:" + in, nil
	})
	res, out, err = pass(context.Background(), req, "ok")
	if err != nil || out != "done:ok" || res == nil {
		t.Fatalf("pass-through broken: err=%v out=%q res=%v", err, out, res)
	}
	if _, out, err = pass(context.Background(), req, "bad"); err == nil || out != "" {
		t.Fatalf("handler errors must pass through unchanged, got err=%v out=%q", err, out)
	}
}

// TestAlertRuleToolsOnMissingRule 告警规则不存在时，alertrule_get / alertrule_apply
// 必须返回可读的错误，而不是让调用方看到断连（修复前是进程崩溃）。
func TestAlertRuleToolsOnMissingRule(t *testing.T) {
	session, _ := startServiceMCP(t, &fakeServiceWorker{})
	for _, tool := range []string{"alertrule_get", "alertrule_apply"} {
		_, err := callTool(t, context.Background(), session, tool, map[string]any{"cluster": "dev", "service": "nobody"})
		if err == nil {
			t.Fatalf("%s on a missing rule must return an error", tool)
		}
		if !strings.Contains(err.Error(), "no alert rule") {
			t.Fatalf("%s: unexpected error text: %v", tool, err)
		}
	}
}

// TestAlertRuleGetExistingRule 存在的规则照常返回（缺失规则不是靠"一律报错"修的）。
func TestAlertRuleGetExistingRule(t *testing.T) {
	session, st := startServiceMCP(t, &fakeServiceWorker{})
	rule := &store.AlertRule{Cluster: "dev", Service: "web", Monitoring: store.Monitoring{
		Enabled: true, PortChecks: []store.PortCheck{{Port: "8080"}},
	}}
	if _, err := alertrule.New(st, nil).Upsert(rule); err != nil {
		t.Fatalf("upsert rule: %v", err)
	}
	raw, err := callTool(t, context.Background(), session, "alertrule_get", map[string]any{"cluster": "dev", "service": "web"})
	if err != nil {
		t.Fatalf("alertrule_get on an existing rule: %v", err)
	}
	var got struct {
		Cluster    string `json:"cluster"`
		Service    string `json:"service"`
		Monitoring struct {
			Enabled bool `json:"enabled"`
		} `json:"monitoring"`
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.Cluster != "dev" || got.Service != "web" || !got.Monitoring.Enabled {
		t.Fatalf("alertrule_get returned %s (err %v)", raw, err)
	}
}

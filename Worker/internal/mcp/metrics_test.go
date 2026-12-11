package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/audit"
)

const policyRefusal = "node worker unreachable: node api /api/v1/local/host: host command execution is disabled by policy (commandPolicy.allowHostExec=false)"

// TestHostExecVerdict 宿主机命令扇出的审计判定：每个目标节点都真正执行了才算
// 成功；节点没执行（不可达 / 策略拒绝，execHost 用负退出码标记）必须判失败并
// 写明原因；命令自身的非零退出不算失败，但要写进 detail。
func TestHostExecVerdict(t *testing.T) {
	ran := func(node string, code int) hostResult { return hostResult{Node: node, ExitCode: code, Output: "out"} }
	refused := func(node string) hostResult {
		return hostResult{Node: node, ExitCode: -1, Output: policyRefusal}
	}
	cases := []struct {
		name    string
		results []hostResult
		wantOK  bool
		wantIn  []string // detail 必须包含的片段
	}{
		{
			name:    "ran everywhere, exit 0",
			results: []hostResult{ran("b-1", 0), ran("b-2", 0)},
			wantOK:  true,
			wantIn:  []string{"ran on 2/2 node(s)", "b-1=0", "b-2=0"},
		},
		{
			name:    "ran everywhere, non-zero exit is not an audit failure",
			results: []hostResult{ran("b-1", 3)},
			wantOK:  true,
			wantIn:  []string{"ran on 1/1 node(s)", "b-1=3"},
		},
		{
			name:    "refused by policy on the only node (the incident)",
			results: []hostResult{refused("10.60.171.176:8090")},
			wantOK:  false,
			wantIn:  []string{"not executed on any of 1 node(s)", "disabled by policy"},
		},
		{
			name:    "partially executed",
			results: []hostResult{ran("b-1", 0), refused("b-2"), ran("b-3", 0)},
			wantOK:  false,
			wantIn:  []string{"ran on 2/3 node(s)", "not executed on 1 node(s)", "b-2: " + policyRefusal},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ok, detail := hostExecVerdict(hostOut{Results: c.results})
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v (detail %q)", ok, c.wantOK, detail)
			}
			for _, want := range c.wantIn {
				if !strings.Contains(detail, want) {
					t.Errorf("detail %q missing %q", detail, want)
				}
			}
		})
	}
}

// TestAuditHostExecRecordsOutcome 经真实 audit store 验证落库的条目：被策略
// 拒绝的命令记 ok=false 并带原因（修复前记 ok=true）；执行了记 ok=true；
// 扇出本身报错（节点不存在等）也落一条 ok=false——特权命令的"尝试"本身就该留痕。
func TestAuditHostExecRecordsOutcome(t *testing.T) {
	st, err := audit.NewStore(":memory:", nil)
	if err != nil {
		t.Fatalf("open audit store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &Handler{audit: st}
	ctx := context.Background()
	last := func(t *testing.T) audit.Entry {
		t.Helper()
		entries := st.List("", 10)
		if len(entries) == 0 {
			t.Fatal("nothing recorded")
		}
		return entries[0]
	}

	// 1) 策略拒绝：命令没有执行
	in := hostIn{Command: "docker service inspect nginxwebui", Node: "node-1"}
	out := hostOut{Results: []hostResult{{Node: "10.60.171.176:8090", ExitCode: -1, Output: policyRefusal}}}
	h.auditHostExec(ctx, in, out, nil)
	e := last(t)
	if e.Action != audit.ActionHostExec || e.OK {
		t.Fatalf("a policy-refused command must be recorded as a failed exec_host_command, got %+v", e)
	}
	if e.Target != "node-1" || e.Command != in.Command {
		t.Errorf("target/command not recorded faithfully: %+v", e)
	}
	if !strings.Contains(e.Detail, "disabled by policy") {
		t.Errorf("detail must carry the refusal reason: %q", e.Detail)
	}

	// 2) 正常执行
	out = hostOut{Results: []hostResult{{Node: "NXYJGLT-ZHYY-b-1", ExitCode: 0}}}
	h.auditHostExec(ctx, in, out, nil)
	if e = last(t); !e.OK || !strings.Contains(e.Detail, "ran on 1/1 node(s)") {
		t.Fatalf("an executed command must be recorded as ok with a node summary, got %+v", e)
	}

	// 3) 扇出报错
	h.auditHostExec(ctx, in, hostOut{}, errors.New(`node "nope" not found`))
	if e = last(t); e.OK || !strings.Contains(e.Detail, "not found") {
		t.Fatalf("a failed fan-out must be recorded as ok=false with the error, got %+v", e)
	}

	// 没有 audit store 时静默（不 panic）
	(&Handler{}).auditHostExec(ctx, in, out, nil)
}

// TestClipAuditText 截断按字符数而不是字节数：中文命令不会切出半个字符。
func TestClipAuditText(t *testing.T) {
	if got := clipAuditText("short", 10); got != "short" {
		t.Fatalf("short text must be returned as is, got %q", got)
	}
	cmd := strings.Repeat("查", auditCommandMax+5)
	got := clipAuditText(cmd, auditCommandMax)
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("clipped text must end with ..., got %q", got)
	}
	if rs := []rune(strings.TrimSuffix(got, "...")); len(rs) != auditCommandMax {
		t.Fatalf("kept %d runes, want %d", len(rs), auditCommandMax)
	}
	// 经 auditAction 落库后仍是合法 UTF-8 且带省略号
	st, err := audit.NewStore(":memory:", nil)
	if err != nil {
		t.Fatalf("open audit store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	(&Handler{audit: st}).auditAction(context.Background(), audit.ActionHostExec, cmd, "", true, strings.Repeat("长", auditDetailMax+1))
	e := st.List("", 1)[0]
	if !strings.HasSuffix(e.Command, "...") || !strings.HasSuffix(e.Detail, "...") {
		t.Fatalf("stored command/detail must be clipped: cmd len %d, detail len %d", len(e.Command), len(e.Detail))
	}
	if strings.ContainsRune(e.Command, '\uFFFD') || strings.ContainsRune(e.Detail, '\uFFFD') {
		t.Fatalf("clipping split a multi-byte character: cmd %q detail %q", e.Command, e.Detail)
	}
}

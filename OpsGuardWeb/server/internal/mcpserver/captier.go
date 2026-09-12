// 集群能力档守卫（P4）：每个集群经管理端 MCP 暴露的能力档
// off < read < write < exec，与 token scope 正交——最终放行 = scope ∩ 档位。
// 档位配置在集群记录（store.Cluster.MCPAccess，集群详情页「MCP 能力」）。
//
// 工具注册时按能力分组套对应包装器（readCluster / auditedCluster /
// execCluster），把「scope 守卫 + 集群档守卫 + 审计」一次装好，避免逐工具
// 手写遗漏。全局类工具（项目/镜像构建/巡检/通知/集群注册）不套，仍只受
// token scope 约束。
package mcpserver

import (
	"context"
	"fmt"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
)

// capTier 集群能力档的内部序（可比较大小）。
type capTier int

const (
	tierOff capTier = iota
	tierRead
	tierWrite
	tierExec
)

// parseTier 把存储里的档位文本转为内部序。空/未知 → tierWrite（默认档，
// 向后兼容：除 exec 外全放行）。与 store.NormalizeMCPTier 同一口径。
func parseTier(s string) capTier {
	switch store.NormalizeMCPTier(s) {
	case store.MCPTierOff:
		return tierOff
	case store.MCPTierRead:
		return tierRead
	case store.MCPTierExec:
		return tierExec
	default:
		return tierWrite
	}
}

// tierName 档位名（错误信息展示用）。
func tierName(t capTier) string {
	switch t {
	case tierOff:
		return "off"
	case tierRead:
		return "read"
	case tierExec:
		return "exec"
	default:
		return "write"
	}
}

// clusterTier 取目标集群的能力档：集群不存在返回可解释错误（提示用
// cluster_list）；无 MCPAccess 配置 = 默认 write。
func (h *Handler) clusterTier(cluster string) (capTier, error) {
	if h.deps.Clusters == nil {
		return tierWrite, fmt.Errorf("cluster service not initialized")
	}
	rec, err := h.deps.Clusters.GetStatic(cluster)
	if err != nil {
		return tierOff, fmt.Errorf("cluster %q: %w (use cluster_list to see available clusters)", cluster, err)
	}
	if rec.MCPAccess == nil {
		return tierWrite, nil // 未配置 = 默认档
	}
	return parseTier(rec.MCPAccess.Tier), nil
}

// clusterGuard 集群能力守卫：目标集群档位不足时返回可解释错误，指引用户到
// 集群详情 → MCP 能力 调整。need 为该工具所需的最低档。cluster 为空直接
// 报错（集群类工具必须带 cluster；跨集群场景由调用方自行处理，如 alert_list）。
func (h *Handler) clusterGuard(cluster string, need capTier, tool string) error {
	if cluster == "" {
		return fmt.Errorf("tool %q requires a cluster argument", tool)
	}
	got, err := h.clusterTier(cluster)
	if err != nil {
		return err
	}
	if got < need {
		return fmt.Errorf("cluster %q is not exposed to MCP at level %q (current: %q); tool %q requires %q — "+
			"enable it in 集群详情 → MCP 能力 (or call cluster_update with mcp_access)",
			cluster, tierName(need), tierName(got), tool, tierName(need))
	}
	return nil
}

// --- 注册包装器：按能力分组，一次装好 scope 守卫 + 集群档守卫 + 审计 ---

// readCluster 包装集群只读工具：只校验集群档 ≥ read（读工具不审计，与既有
// audited 只覆盖写工具的口径一致）。
func readCluster[In any, Out any](h *Handler, tool string, clusterOf func(In) string,
	fn func(ctx context.Context, in In) (Out, error),
) func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Out, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		if err := h.clusterGuard(clusterOf(in), tierRead, tool); err != nil {
			return nil, zero, err
		}
		out, err := fn(ctx, in)
		if err != nil {
			return nil, zero, err
		}
		return nil, out, nil
	}
}

// auditedCluster 包装集群写工具：write scope 守卫 → 集群档 ≥ write → 审计。
func auditedCluster[In any, Out any](h *Handler, tool string, clusterOf func(In) string,
	argsOf func(In) map[string]string,
	fn func(ctx context.Context, in In) (Out, error),
) func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Out, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		if err := h.writeGuard(ctx, tool); err != nil {
			return nil, zero, err
		}
		if err := h.clusterGuard(clusterOf(in), tierWrite, tool); err != nil {
			return nil, zero, err
		}
		start := time.Now()
		out, err := fn(ctx, in)
		h.auditWrite(ctx, tool, summarizeArgs(argsOf(in)), err, start)
		if err != nil {
			return nil, zero, err
		}
		return nil, out, nil
	}
}

// execCluster 包装集群 exec 工具：exec scope 守卫 → 集群档 = exec → 审计。
// 原全局开关 mcp.exec_enabled 已废弃，exec 可用性完全由目标集群档决定。
func execCluster[In any, Out any](h *Handler, tool string, clusterOf func(In) string,
	argsOf func(In) map[string]string,
	fn func(ctx context.Context, in In) (Out, error),
) func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Out, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		if err := h.execScopeGuard(ctx, tool); err != nil {
			return nil, zero, err
		}
		if err := h.clusterGuard(clusterOf(in), tierExec, tool); err != nil {
			return nil, zero, err
		}
		start := time.Now()
		out, err := fn(ctx, in)
		h.auditWrite(ctx, tool, summarizeArgs(argsOf(in)), err, start)
		if err != nil {
			return nil, zero, err
		}
		return nil, out, nil
	}
}

// 纳管工具（inventory_*）：集群纳管清单的读写——声明 OpsGuard 之外要纳管的
// 外部对象（独立容器 / 宿主机服务）。swarm service 不走这里，由 service_deploy
// 的 config 声明。分类（category）与页面「纳管」列表共用同一词表，落库前经
// store.NormalizeCategory 归一（business→service）。
package mcpserver

import (
	"context"
	"fmt"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
)

const inventoryCategoryHint = "canonical categories: service (业务服务) | middleware (中间件) | infra (基础设施); custom values allowed. The legacy value business is normalized to service."

type inventoryListIn struct {
	Cluster string `json:"cluster" description:"Cluster name (from cluster_list)"`
}

type inventoryListOut struct {
	Items []store.InventoryItem `json:"items"`
	Hint  string                `json:"hint,omitempty"`
}

type inventorySaveIn struct {
	Cluster string `json:"cluster" description:"Cluster name"`
	// Item 与页面「纳管」表单同一 JSON 形态：{name, type, ref, node?, ports?,
	// category?, desc?, monitoring?}。
	Item store.InventoryItem `json:"item" description:"Inventory item: {name, type: standalone-container|host-service, ref, node?, ports?, category?, desc?, monitoring?}. node is required for standalone-container. category: service|middleware|infra or custom."`
	// OriginalName 空 = 新增（重名报错）；非空 = 按该名称定位并整体替换
	// （支持改名），条目不存在报错。
	OriginalName string `json:"original_name,omitempty" description:"Empty = add a new item (duplicate name is an error). Non-empty = replace the existing item with this name (allows renaming)."`
}

type inventoryRemoveIn struct {
	Cluster string `json:"cluster" description:"Cluster name"`
	Name    string `json:"name" description:"Inventory item name to delete"`
	Confirm bool   `json:"confirm,omitempty" description:"Must be true (removes the item and its synced alert rules)"`
}

func (h *Handler) registerInventoryTools(s *mcp.Server) {
	// inventory_list
	mcp.AddTool(s, &mcp.Tool{
		Name:        "inventory_list",
		Description: "List a cluster's managed-object inventory: external objects declared for management (standalone containers / host services), each with its category. OpsGuard-deployed swarm services are NOT here — use service_list.",
	}, readCluster(h, "inventory_list",
		func(in inventoryListIn) string { return in.Cluster },
		func(ctx context.Context, in inventoryListIn) (inventoryListOut, error) {
			rec, err := h.deps.Clusters.GetStatic(in.Cluster)
			if err != nil {
				return inventoryListOut{}, err
			}
			items := []store.InventoryItem{}
			if rec.Inventory != nil {
				items = rec.Inventory.Items
			}
			return inventoryListOut{Items: items, Hint: inventoryCategoryHint}, nil
		}))

	// inventory_save
	mcp.AddTool(s, &mcp.Tool{
		Name:        "inventory_save",
		Description: "Add or update one managed-object inventory item (standalone container / host service). " + inventoryCategoryHint + " Items with monitoring.enabled sync an alert rule automatically.",
	}, auditedCluster(h, "inventory_save",
		func(in inventorySaveIn) string { return in.Cluster },
		func(in inventorySaveIn) map[string]string {
			return map[string]string{"cluster": in.Cluster, "item": in.Item.Name, "original_name": in.OriginalName}
		},
		func(ctx context.Context, in inventorySaveIn) (inventoryListOut, error) {
			oldInv := h.staticInventory(in.Cluster)
			var (
				rec *store.Cluster
				err error
			)
			if in.OriginalName == "" {
				rec, err = h.deps.Clusters.AddInventoryItem(ctx, in.Cluster, &in.Item)
			} else {
				rec, err = h.deps.Clusters.UpdateInventoryItem(ctx, in.Cluster, in.OriginalName, &in.Item)
			}
			if err != nil {
				return inventoryListOut{}, err
			}
			h.syncRulesAfterInventory(ctx, in.Cluster, oldInv, rec.Inventory)
			return inventoryListOut{Items: rec.Inventory.Items, Hint: inventoryCategoryHint}, nil
		}))

	// inventory_remove
	mcp.AddTool(s, &mcp.Tool{
		Name:        "inventory_remove",
		Description: "Delete a managed-object inventory item (and any alert rule synced from it). Destructive: requires confirm=true.",
	}, auditedCluster(h, "inventory_remove",
		func(in inventoryRemoveIn) string { return in.Cluster },
		func(in inventoryRemoveIn) map[string]string {
			return map[string]string{"cluster": in.Cluster, "name": in.Name}
		},
		func(ctx context.Context, in inventoryRemoveIn) (inventoryListOut, error) {
			if !in.Confirm {
				return inventoryListOut{}, fmt.Errorf("removing inventory item %q on cluster %q also drops its synced alert rule; "+
					"restate this impact to the user and set confirm=true to proceed", in.Name, in.Cluster)
			}
			oldInv := h.staticInventory(in.Cluster)
			rec, err := h.deps.Clusters.DeleteInventoryItem(ctx, in.Cluster, in.Name)
			if err != nil {
				return inventoryListOut{}, err
			}
			h.syncRulesAfterInventory(ctx, in.Cluster, oldInv, rec.Inventory)
			return inventoryListOut{Items: rec.Inventory.Items, Hint: inventoryCategoryHint}, nil
		}))
}

// staticInventory 读当前清单作为规则同步的 diff 基准；读失败返回 nil（不阻断）。
func (h *Handler) staticInventory(clusterName string) *store.InventoryConfig {
	if rec, err := h.deps.Clusters.GetStatic(clusterName); err == nil && rec != nil {
		return rec.Inventory
	}
	return nil
}

// syncRulesAfterInventory 清单变更后同步告警规则（与页面 API 同一路径：带
// monitoring 的条目自动 upsert 一条规则）。失败仅记日志、不回滚清单——下次
// 保存会再同步。
func (h *Handler) syncRulesAfterInventory(ctx context.Context, clusterName string, oldInv, newInv *store.InventoryConfig) {
	if h.deps.AlertRules == nil {
		return
	}
	if err := h.deps.AlertRules.SyncFromInventory(clusterName, oldInv, newInv); err != nil {
		h.log.Error("alert rule sync from inventory failed", "cluster", clusterName, "err", err)
	}
}

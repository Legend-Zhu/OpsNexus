// Package store — inventory types: declares what a cluster manages beyond
// OpsGuard-deployed swarm services (standalone containers, host services).
//
// Design principle: NO auto-detection. Every managed object is explicitly
// declared in the inventory; "中间件" is a category label, not a type.
// See docs/集群纳管清单方案.md.
package store

import (
	"fmt"
	"strconv"
	"strings"
)

// InventoryConfig is the cluster's managed-object inventory (external objects
// not deployed by OpsGuard). Stored inside store.Cluster.Inventory.
type InventoryConfig struct {
	Items []InventoryItem `json:"items" yaml:"items"`
}

// InventoryItem declares one externally-managed object.
type InventoryItem struct {
	// Name is the display name (unique within a cluster's inventory).
	Name string `json:"name" yaml:"name"`
	// Type: "standalone-container" (docker run) or "host-service" (systemd /
	// bare process / port). swarm-service is NOT an inventory type — those are
	// declared by config.Service at deploy time.
	Type string `json:"type" yaml:"type"`
	// Ref: standalone-container → container name (docker ps); host-service →
	// "host" 或 "host:port"（兼容旧格式，ref 里的端口并入 Ports 探测列表）。
	Ref string `json:"ref" yaml:"ref"`
	// Node is the hostname of the node where the object lives. Required for
	// standalone-container (so we know which node to query); optional for
	// host-service (Ref already carries the host).
	Node string `json:"node,omitempty" yaml:"node,omitempty"`
	// Ports 显式声明的端口列表（如 r-nacos 的 8848/9848/9849）。
	//   - standalone-container: 声明时作为对外端口展示；未声明则取容器实况端口
	//   - host-service: 与 ref 中的端口合并为探活端口列表，逐个探活后聚合状态
	Ports []string `json:"ports,omitempty" yaml:"ports,omitempty"`
	// Category is a classification label: "service"（业务服务）, "middleware",
	// "infra", or a custom value. It is NOT the type — a swarm service,
	// standalone container, and host-service can all be "middleware".
	// Legacy value "business" is normalized to "service" (NormalizeCategory).
	Category string `json:"category" yaml:"category"`
	// Desc is an optional human-readable description.
	Desc string `json:"desc,omitempty" yaml:"desc,omitempty"`
	// Monitoring reuses store.Monitoring (PortCheck/HTTPCheck/LogCheck/
	// ResourceThreshold) — the same schema as config.Monitoring and AlertRule,
	// so no new monitoring type is introduced.
	Monitoring *Monitoring `json:"monitoring,omitempty" yaml:"monitoring,omitempty"`
}

// Inventory type constants.
const (
	InvStandaloneContainer = "standalone-container"
	InvHostService         = "host-service"
)

// categoryAliases 把历史/别名分类值归一到页面标准词表（CATEGORIES：
// service=业务服务 / middleware=中间件 / infra=基础设施）。business 是早期
// 文档里「业务」的写法，归一为 service——否则页面上会落到「其他」桶。
var categoryAliases = map[string]string{
	"business": "service",
}

// NormalizeCategory 归一分类值：命中别名返回标准值，其余（含自定义值、
// 空值）原样返回。部署（swarm labels.category）与纳管（item.category）两条
// 链路共用，保证页面上分类口径一致。
func NormalizeCategory(category string) string {
	if alias, ok := categoryAliases[strings.ToLower(strings.TrimSpace(category))]; ok {
		return alias
	}
	return category
}

// Validate checks basic field requirements. Returns nil if valid.
func (item *InventoryItem) Validate() error {
	// 归一历史分类值（business→service），使落库数据与页面标准词表一致。
	item.Category = NormalizeCategory(item.Category)
	if item.Name == "" {
		return fmt.Errorf("inventory item: name is required")
	}
	if item.Type != InvStandaloneContainer && item.Type != InvHostService {
		return fmt.Errorf("inventory item %q: invalid type %q (want %q or %q)",
			item.Name, item.Type, InvStandaloneContainer, InvHostService)
	}
	if item.Ref == "" {
		return fmt.Errorf("inventory item %q: ref is required", item.Name)
	}
	if item.Type == InvStandaloneContainer && item.Node == "" {
		return fmt.Errorf("inventory item %q: node is required for standalone-container", item.Name)
	}
	for _, p := range item.Ports {
		if !validPort(p) {
			return fmt.Errorf("inventory item %q: invalid port %q (want 1-65535)", item.Name, p)
		}
	}
	if err := ValidateMonitoring(item.Monitoring); err != nil {
		return fmt.Errorf("inventory item %q: monitoring: %w", item.Name, err)
	}
	return nil
}

// validPort 校验端口字符串（1-65535 的数字）。
func validPort(p string) bool {
	if p == "" {
		return false
	}
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

// Validate checks all items in the config. Returns nil if all valid.
func (ic *InventoryConfig) Validate() error {
	seen := map[string]bool{}
	for i := range ic.Items {
		if err := ic.Items[i].Validate(); err != nil {
			return err
		}
		if seen[ic.Items[i].Name] {
			return fmt.Errorf("inventory item name %q is duplicated", ic.Items[i].Name)
		}
		seen[ic.Items[i].Name] = true
	}
	return nil
}

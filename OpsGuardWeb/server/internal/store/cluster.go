// Cluster registry persistence: key cluster/<name> -> JSON Cluster.
// Token is persisted but never serialised to clients (json:"-"); the API
// layer returns the masked form.
package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
)

// ClusterStatus 集群接入状态。
type ClusterStatus string

const (
	ClusterOnline  ClusterStatus = "online"
	ClusterOffline ClusterStatus = "offline"
)

// Cluster 是集群注册表条目（对应设计方案 §七 cluster/<name>）。
type Cluster struct {
	Name string `json:"name"`
	// ProjectID 所属项目（管理层级「项目 → 集群」）；空 = 未归属。
	ProjectID string `json:"project_id,omitempty"`
	WorkerURL string `json:"worker_url"`
	// WorkerHTTPURL Worker 的 HTTP 端点（默认 http://<管理节点IP>:8080），
	// /mcp 与 /healthz 的基地址；与 gRPC 管理端口（WorkerURL，默认 9080）是
	// 两个独立端口。空 = 旧记录（MCP 地址沿用 mcp_url 原值）。
	WorkerHTTPURL string `json:"worker_http_url,omitempty"`
	// RelayAddr 集群镜像中继端点（host:port，与各节点 daemon.json 的
	// insecure-registries 一致，如 10.60.171.232:6060）。镜像 tag 滚动更新
	// 只配 tag 时由此拼出可拉引用 <relay>/<repo>:<tag>；空 = 未配置（此时
	// 分发要求调用方给出完整 image 引用，或服务镜像自带 registry 前缀）。
	RelayAddr     string        `json:"relay_addr,omitempty"`
	MCPURL        string        `json:"mcp_url,omitempty"`
	Token         string        `json:"token,omitempty"` // 落盘持久化；对外响应经 Public() 抹除
	Desc          string        `json:"desc,omitempty"`
	Status        ClusterStatus `json:"status"`
	LastSeen      time.Time     `json:"last_seen"`
	// HasToken 仅在 Public() 输出时填充：true=已配 token。不暴露值本身。
	HasToken bool `json:"has_token,omitempty"`
	// Inventory 纳管清单：声明集群里要纳管的外部对象（非 OpsGuard 部署的
	// swarm service）。nil = 空清单（旧记录不受影响）。
	Inventory *InventoryConfig `json:"inventory,omitempty"`
	// NodeMonitoring 宿主机资源阈值（集群级，对本集群全部 swarm 节点生效）。
	// 由 server 侧 nodemon 循环周期采样各节点 host CPU/内存评估翻转，事件走
	// ingest 管线聚合成告警；与 AlertRule 不同，配置不下发 Worker。
	// nil = 未配置（旧记录不受影响）。
	NodeMonitoring *NodeMonitoring `json:"nodeMonitoring,omitempty"`
	// MCPAccess 该集群经管理端 MCP 暴露的能力档（集群级）。nil = 默认
	// write（除 exec 外全放行，向后兼容）。见 MCPTier。
	MCPAccess *ClusterMCPAccess `json:"mcpAccess,omitempty"`
	// Err 最近一次健康探测错误（不持久化，运行时填充）
	Err string `json:"-"`
}

// NodeMonitoring 宿主机资源阈值配置（集群级）。
// 语义与 ResourceThreshold 对齐（百分比阈值、>= 触发），但作用对象是
// swarm 节点的宿主机整体（/proc 采样），不是某个服务的容器聚合。
type NodeMonitoring struct {
	Enabled bool `json:"enabled"`
	// CPUThreshold 宿主机 CPU 占用率阈值（百分比 1-100；0 = 不检查 CPU）。
	CPUThreshold int `json:"cpuThreshold,omitempty"`
	// MemThreshold 宿主机内存占用率阈值（百分比 1-100；0 = 不检查内存）。
	MemThreshold int `json:"memThreshold,omitempty"`
}

// Validate 校验阈值范围。Enabled=false 时允许全零阈值（整体停用的合法载荷）。
func (m *NodeMonitoring) Validate() error {
	if m == nil {
		return nil
	}
	for name, v := range map[string]int{"cpuThreshold": m.CPUThreshold, "memThreshold": m.MemThreshold} {
		if v < 0 || v > 100 {
			return fmt.Errorf("nodeMonitoring: %s must be 1-100 (0 = off), got %d", name, v)
		}
	}
	if m.Enabled && m.CPUThreshold == 0 && m.MemThreshold == 0 {
		return fmt.Errorf("nodeMonitoring: cpuThreshold/memThreshold 至少配置一个（0 = 不检查）")
	}
	return nil
}

// Public 返回去除敏感字段（Token）的对外视图，保留 HasToken 布尔标记与
// 最近一次探测错误（Err，供前端展示离线原因）。
func (c *Cluster) Public() *Cluster {
	out := *c
	out.HasToken = c.Token != ""
	out.Token = ""
	return &out
}

// MCPTier 集群经管理端 MCP 暴露的能力档（递增包含）。语义与 token scope
// 对齐但维度不同：scope 管「谁能调」，档位管「这个集群的什么能力能暴露」。
type MCPTier string

const (
	// MCPTierOff 不经 MCP 暴露任何集群能力（cluster_list/cluster_get 仍可见）。
	MCPTierOff MCPTier = "off"
	// MCPTierRead 只读：查询/日志/指标/拨测/告警读取/排查。
	MCPTierRead MCPTier = "read"
	// MCPTierWrite read + 全部变更（部署/扩缩/删除/纳管/规则处置）。
	MCPTierWrite MCPTier = "write"
	// MCPTierExec write + 命令执行（service_exec / node_exec，最高危）。
	MCPTierExec MCPTier = "exec"
)

// ClusterMCPAccess 集群的 MCP 能力档配置（集群级）。
// 已定：单集群单档位，不做能力组细化。
type ClusterMCPAccess struct {
	// Tier off | read | write | exec；空/未知按 write 处理（见 NormalizeMCPTier）。
	Tier string `json:"tier"`
}

// NormalizeMCPTier 把任意取值归一到合法档位：显式 off/read/exec 保留，
// 其余（含空串、write、未知值）一律 write——默认档，向后兼容。
func NormalizeMCPTier(s string) MCPTier {
	switch MCPTier(s) {
	case MCPTierOff, MCPTierRead, MCPTierExec:
		return MCPTier(s)
	default:
		return MCPTierWrite
	}
}

// Validate 校验档位取值（仅接受四档之一）。nil 合法（= 默认 write）。
func (m *ClusterMCPAccess) Validate() error {
	if m == nil {
		return nil
	}
	switch MCPTier(m.Tier) {
	case MCPTierOff, MCPTierRead, MCPTierWrite, MCPTierExec:
		return nil
	}
	return fmt.Errorf("mcpAccess: tier must be one of off|read|write|exec, got %q", m.Tier)
}

// clusterKey 返回注册表 key。
func clusterKey(name string) string { return BucketCluster + "/" + name }

// PutCluster 写入（新增或更新）集群注册表条目。
func (s *Store) PutCluster(c *Cluster) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal cluster %q: %w", c.Name, err)
	}
	return s.db.Put([]byte(clusterKey(c.Name)), data, nil)
}

// GetCluster 读取单个集群；不存在时返回 (nil, nil)。
func (s *Store) GetCluster(name string) (*Cluster, error) {
	raw, err := s.get(clusterKey(name))
	if err == leveldb.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c Cluster
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("decode cluster %q: %w", name, err)
	}
	return &c, nil
}

// DeleteCluster 删除集群注册表条目。
func (s *Store) DeleteCluster(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Delete([]byte(clusterKey(name)), nil)
}

// ListClusters 列出全部集群（按 name 字典序，即注册顺序）。
func (s *Store) ListClusters() ([]*Cluster, error) {
	var out []*Cluster
	err := s.iterate(BucketCluster+"/", func(key string, value []byte) error {
		if strings.HasPrefix(key, BucketCluster+"/idx/") {
			return nil // 跳过复合索引
		}
		var c Cluster
		if err := json.Unmarshal(value, &c); err != nil {
			return fmt.Errorf("decode cluster %q: %w", key, err)
		}
		out = append(out, &c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

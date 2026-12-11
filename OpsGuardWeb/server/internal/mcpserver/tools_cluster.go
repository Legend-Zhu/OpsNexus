// 集群工具（cluster_*）：纳管（add 探活）、注册表 CRUD、聚合事件查询。
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
)

type clusterListIn struct {
	Project string `json:"project,omitempty" description:"Filter by project name (resolves to id)"`
}

type clusterOut struct {
	Name     string `json:"name"`
	Status   string `json:"status"` // online | offline
	Project  string `json:"project,omitempty"`
	Desc     string `json:"desc,omitempty"`
	LastSeen string `json:"last_seen,omitempty"`
	Err      string `json:"err,omitempty"`
	// MCPAccess 该集群经管理端 MCP 暴露的能力档（off|read|write|exec）。
	// 决定该集群的集群类工具是否可用；配置在集群详情 → MCP 能力。
	MCPAccess string `json:"mcp_access,omitempty"`
}

// mcpAccessOf 集群记录的档位名（无配置 = 默认 write）。
func mcpAccessOf(c *store.Cluster) string {
	if c.MCPAccess == nil {
		return string(store.MCPTierWrite)
	}
	return string(store.NormalizeMCPTier(c.MCPAccess.Tier))
}

// mcpAccessIn cluster_update 的 mcp_access 入参 → 存储对象：空 = nil（保持
// 现状，不修改）；非空 = 显式设置档位（合法性交 service.Validate）。
func mcpAccessIn(tier string) *store.ClusterMCPAccess {
	if tier == "" {
		return nil
	}
	return &store.ClusterMCPAccess{Tier: tier}
}

type clusterListOut struct {
	Items []clusterOut `json:"items"`
	Hint  string       `json:"hint,omitempty"`
}

type clusterNameIn struct {
	Name string `json:"name" description:"Cluster name (from cluster_list)"`
}

type clusterAddIn struct {
	Name string `json:"name" description:"Cluster name (letters/digits/. _ -, 1-63 chars)"`
	// WorkerURL Worker gRPC 管理端点（默认 :9080）。
	WorkerURL string `json:"worker_url" description:"Worker gRPC endpoint, e.g. 10.0.1.5:9080"`
	// WorkerHTTPURL Worker HTTP 端点（默认 :8080），/mcp 与 /healthz 同端口。
	WorkerHTTPURL string `json:"worker_http_url,omitempty" description:"Worker HTTP endpoint, e.g. http://10.0.1.5:8080 — a separate port from gRPC; serves /mcp and /healthz. MCP endpoint defaults to {worker_http_url}/mcp"`
	// RelayAddr 集群镜像中继端点（host:port，无 scheme）。
	RelayAddr string `json:"relay_addr,omitempty" description:"Image registry relay endpoint host:port (no scheme), must equal each node's daemon.json insecure-registries entry. Empty = fall back to worker_http_url host:port. Used to build image references for distribute/update"`
	Token     string `json:"token,omitempty" description:"Worker bearer token if auth enabled on the worker"`
	Project   string `json:"project,omitempty" description:"Project name or id to attach the cluster to"`
	Desc      string `json:"desc,omitempty" description:"Human-readable description"`
}

type clusterUpdateIn struct {
	Name string `json:"name" description:"Cluster name to update"`
	// WorkerURL Worker gRPC 管理端点（默认 :9080）。
	WorkerURL string `json:"worker_url,omitempty" description:"New Worker gRPC endpoint (empty = keep)"`
	// WorkerHTTPURL Worker HTTP 端点（默认 :8080）；变化时自动推导的 mcp_url 跟随更新。
	WorkerHTTPURL string `json:"worker_http_url,omitempty" description:"New Worker HTTP endpoint, e.g. http://10.0.1.5:8080 (empty = keep)"`
	// RelayAddr 集群镜像中继端点（host:port，无 scheme）；经网闸接入的集群
	// 中继点（集群内网地址）与 HTTP 地址（网闸映射）不同，必须显式配置。
	RelayAddr string `json:"relay_addr,omitempty" description:"New image registry relay endpoint host:port (no scheme), must equal each node's daemon.json insecure-registries entry (empty = keep; e.g. 10.50.139.133:6000 for gate-way clusters whose relay differs from worker_http_url)"`
	Token     string `json:"token,omitempty" description:"New bearer token (empty = keep existing)"`
	Project   string `json:"project,omitempty" description:"New project name/id (empty string clears membership; use - to keep)"`
	Desc      string `json:"desc,omitempty" description:"New description (empty = keep)"`
	// MCPAccess 该集群经管理端 MCP 暴露的能力档：off|read|write|exec。
	// 空 = 保持现状。exec 需显式设为 exec 才允许 service_exec/node_exec。
	MCPAccess string `json:"mcp_access,omitempty" description:"MCP capability tier for this cluster: off|read|write|exec (empty = keep). Set exec to allow service_exec/node_exec on it."`
}

type clusterRemoveIn struct {
	Name    string `json:"name" description:"Cluster name to remove from management"`
	Confirm bool   `json:"confirm,omitempty" description:"Must be true (stops event subscription, alert rules, MCP link for this cluster)"`
}

type clusterEventsIn struct {
	Name    string `json:"name" description:"Cluster name"`
	Service string `json:"service,omitempty" description:"Filter by service name"`
	Type    string `json:"type,omitempty" description:"Filter by event type (port_down|http_unhealthy|log_match|resource_over|resource_recovered|post_deploy_failed|container_down|recovered|patrol_failed)"`
	Limit   int    `json:"limit,omitempty" description:"Max events (default 20, max 100)"`
}

type clusterEventsOut struct {
	Items []store.IngestEvent `json:"items"`
}

func (h *Handler) registerClusterTools(s *mcp.Server) {
	// cluster_list
	addTool(h, s, &mcp.Tool{
		Name:        "cluster_list",
		Description: "List managed clusters with online/offline status and each cluster's MCP access tier (off|read|write|exec). Every cluster-scoped tool needs a cluster name from here. A cluster whose tier is \"off\" exposes no cluster capability to MCP.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in clusterListIn) (*mcp.CallToolResult, clusterListOut, error) {
		items, err := h.deps.Clusters.List(ctx)
		if err != nil {
			return nil, clusterListOut{}, err
		}
		projectID := ""
		if in.Project != "" {
			projectID, err = h.resolveProjectID(in.Project)
			if err != nil {
				return nil, clusterListOut{}, err
			}
		}
		out := make([]clusterOut, 0, len(items))
		for _, c := range items {
			if projectID != "" && c.ProjectID != projectID {
				continue
			}
			out = append(out, clusterOut{
				Name:      c.Name,
				Status:    string(c.Status),
				Project:   c.ProjectID,
				Desc:      c.Desc,
				LastSeen:  formatTime(c.LastSeen),
				Err:       c.Err,
				MCPAccess: mcpAccessOf(c),
			})
		}
		return nil, clusterListOut{Items: out,
				Hint: "use these names as the cluster parameter of service_*/node_*/probe_* tools; mcp_access shows the cluster's MCP capability tier"},
			nil
	})

	// cluster_get
	addTool(h, s, &mcp.Tool{
		Name:        "cluster_get",
		Description: "Get one cluster with live health probe result (may be slow: probes the worker) and its MCP access tier.",
	}, readCluster(h, "cluster_get",
		func(in clusterNameIn) string { return in.Name },
		func(ctx context.Context, in clusterNameIn) (clusterOut, error) {
			c, err := h.deps.Clusters.Get(ctx, in.Name)
			if err != nil {
				return clusterOut{}, err
			}
			return clusterOut{
				Name:      c.Name,
				Status:    string(c.Status),
				Project:   c.ProjectID,
				Desc:      c.Desc,
				LastSeen:  formatTime(c.LastSeen),
				Err:       c.Err,
				MCPAccess: mcpAccessOf(c),
			}, nil
		}))

	// cluster_add（纳管）
	addTool(h, s, &mcp.Tool{
		Name:        "cluster_add",
		Description: "Onboard a cluster: probes the Worker gRPC endpoint (must be reachable and a swarm manager) and, when worker_http_url is given, its HTTP /healthz (the /mcp port) before saving. The probe error is returned verbatim on failure.",
	}, audited(h, "cluster_add",
		func(in clusterAddIn) map[string]string {
			return map[string]string{"name": in.Name, "worker_url": in.WorkerURL, "worker_http_url": in.WorkerHTTPURL, "project": in.Project}
		},
		func(ctx context.Context, in clusterAddIn) (clusterOut, error) {
			if err := h.checkClusterURLAllowed(in.WorkerURL); err != nil {
				return clusterOut{}, err
			}
			if in.WorkerHTTPURL != "" {
				if err := h.checkClusterURLAllowed(in.WorkerHTTPURL); err != nil {
					return clusterOut{}, err
				}
			}
			projectID := ""
			if in.Project != "" {
				var err error
				if projectID, err = h.resolveProjectID(in.Project); err != nil {
					return clusterOut{}, err
				}
			}
			c, err := h.deps.Clusters.Add(ctx, &store.Cluster{
				Name:          in.Name,
				WorkerURL:     in.WorkerURL,
				WorkerHTTPURL: in.WorkerHTTPURL,
				RelayAddr:     in.RelayAddr,
				Token:         in.Token,
				ProjectID:     projectID,
				Desc:          in.Desc,
			})
			if err != nil {
				return clusterOut{}, err
			}
			return clusterOut{Name: c.Name, Status: string(c.Status), Project: c.ProjectID,
				Desc: c.Desc, LastSeen: formatTime(c.LastSeen), MCPAccess: mcpAccessOf(c)}, nil
		}))

	// cluster_update
	addTool(h, s, &mcp.Tool{
		Name:        "cluster_update",
		Description: "Update cluster endpoint/description/MCP access tier. Empty fields keep existing values (token included). Pass project=\"\" to detach from its project. mcp_access sets the cluster's MCP capability tier (off|read|write|exec) — exec must be set explicitly to allow service_exec/node_exec on it.",
	}, audited(h, "cluster_update",
		func(in clusterUpdateIn) map[string]string {
			return map[string]string{"name": in.Name, "worker_url": in.WorkerURL, "worker_http_url": in.WorkerHTTPURL, "relay_addr": in.RelayAddr, "mcp_access": in.MCPAccess}
		},
		func(ctx context.Context, in clusterUpdateIn) (clusterOut, error) {
			if in.WorkerURL != "" {
				if err := h.checkClusterURLAllowed(in.WorkerURL); err != nil {
					return clusterOut{}, err
				}
			}
			if in.WorkerHTTPURL != "" {
				if err := h.checkClusterURLAllowed(in.WorkerHTTPURL); err != nil {
					return clusterOut{}, err
				}
			}
			cur, err := h.deps.Clusters.GetStatic(in.Name)
			if err != nil {
				return clusterOut{}, err
			}
			projectID := cur.ProjectID
			if in.Project != "-" && in.Project != cur.ProjectID {
				// "-" 保留原归属；其余按名字解析（空串=解除归属）
				if in.Project != "" {
					if projectID, err = h.resolveProjectID(in.Project); err != nil {
						return clusterOut{}, err
					}
				} else {
					projectID = ""
				}
			}
			c, err := h.deps.Clusters.Update(ctx, &store.Cluster{
				Name:          in.Name,
				WorkerURL:     in.WorkerURL,
				WorkerHTTPURL: in.WorkerHTTPURL,
				RelayAddr:     in.RelayAddr,
				Token:         in.Token,
				ProjectID:     projectID,
				Desc:          in.Desc,
				MCPAccess:     mcpAccessIn(in.MCPAccess),
			})
			if err != nil {
				return clusterOut{}, err
			}
			return clusterOut{Name: c.Name, Status: string(c.Status), Project: c.ProjectID,
				Desc: c.Desc, LastSeen: formatTime(c.LastSeen), MCPAccess: mcpAccessOf(c)}, nil
		}))

	// cluster_remove
	addTool(h, s, &mcp.Tool{
		Name:        "cluster_remove",
		Description: "Remove a cluster from management: stops its event subscription, cleans its alert rules, disconnects its MCP link. The cluster itself is untouched. Destructive: requires confirm=true.",
	}, audited(h, "cluster_remove",
		func(in clusterRemoveIn) map[string]string { return map[string]string{"name": in.Name} },
		func(ctx context.Context, in clusterRemoveIn) (clusterOut, error) {
			if !in.Confirm {
				svcCount := -1
				if cli, err := h.deps.Clusters.WorkerClient(in.Name); err == nil {
					if items, err := cli.ListWorkloads(ctx, ""); err == nil {
						svcCount = len(items)
					}
				}
				msg := fmt.Sprintf("removing cluster %q stops its monitoring/alerting and detaches it from the platform", in.Name)
				if svcCount >= 0 {
					msg += fmt.Sprintf(" (it currently runs %d service(s); the services themselves are NOT deleted)", svcCount)
				}
				return clusterOut{}, fmt.Errorf("%s; restate this impact to the user, and set confirm=true once they agree", msg)
			}
			c, err := h.deps.Clusters.GetStatic(in.Name)
			if err != nil {
				return clusterOut{}, err
			}
			if err := h.deps.Clusters.Remove(ctx, in.Name); err != nil {
				return clusterOut{}, err
			}
			return clusterOut{Name: c.Name, Status: "removed"}, nil
		}))

	// cluster_events
	addTool(h, s, &mcp.Tool{
		Name:        "cluster_events",
		Description: "Query aggregated monitor events ingested from the cluster (server-side store, includes recovery events). For the live worker-side raw queue use it via investigation; this is the alerting-grade view.",
	}, readCluster(h, "cluster_events",
		func(in clusterEventsIn) string { return in.Name },
		func(ctx context.Context, in clusterEventsIn) (clusterEventsOut, error) {
			cli, err := h.workerClient(in.Name)
			if err != nil {
				return clusterEventsOut{}, err
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 20
			}
			if limit > 100 {
				limit = 100
			}
			raw, err := cli.Events(ctx, in.Service, in.Type, 0, limit)
			if err != nil {
				return clusterEventsOut{}, err
			}
			var out clusterEventsOut
			if len(raw) > 0 && string(raw) != "null" {
				if err := json.Unmarshal(raw, &out.Items); err != nil {
					return clusterEventsOut{}, fmt.Errorf("decode events: %w", err)
				}
			}
			if out.Items == nil {
				out.Items = []store.IngestEvent{}
			}
			return out, nil
		}))
}

// resolveProjectID 项目名或 id → id。名字大小写敏感精确匹配，其次按 id。
func (h *Handler) resolveProjectID(nameOrID string) (string, error) {
	projects, err := h.deps.Clusters.ListProjects()
	if err != nil {
		return "", err
	}
	for _, p := range projects {
		if p.Name == nameOrID || p.ID == nameOrID {
			return p.ID, nil
		}
	}
	return "", fmt.Errorf("project %q not found (use project_list)", nameOrID)
}

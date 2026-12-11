// 服务工具（service_*）：经 Worker 编排的部署/更新/扩缩/重启/删除/日志/
// 操作轮询/审计。全部要求 cluster 参数路由到目标集群。
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/workerproxy"
)

const deployHint = "operation is async: poll service_operation until status=done|failed (or healthy) before concluding success."

type clusterServiceIn struct {
	Cluster string `json:"cluster" description:"Cluster name (from cluster_list)"`
	Label   string `json:"label,omitempty" description:"Filter by label, e.g. app=web"`
}

type clusterServiceNameIn struct {
	Cluster string `json:"cluster" description:"Cluster name (from cluster_list)"`
	Service string `json:"service" description:"Service name"`
}

type serviceDeployIn struct {
	Cluster string `json:"cluster" description:"Cluster name (from cluster_list)"`
	Config  string `json:"config" description:"Worker service config, full YAML or JSON (same format as the platform deploy page / Worker deploy_service)"`
	// Category 服务分类，对应页面「部署」列表的分类列。省略时保留 config
	// 里已有的 service.labels.category（不注入、不覆盖）。
	Category string `json:"category,omitempty" description:"Service category written to service.labels.category (the deploy page '分类' column). Canonical: service (业务服务) | middleware (中间件) | infra (基础设施); custom values allowed. Empty = keep whatever labels.category the config already carries."`
}

type serviceUpdateIn struct {
	Cluster string `json:"cluster" description:"Cluster name"`
	Service string `json:"service" description:"Service name to update"`
	Config  string `json:"config" description:"New full service config (YAML/JSON); get the current one via service_get.config first"`
	// Category 语义同 service_deploy：省略保留 config 已带的分类。
	Category string `json:"category,omitempty" description:"Service category written to service.labels.category. Empty = keep the config's existing labels.category (pass one explicitly to set/change it, or service_get to read the current value)."`
}

type serviceScaleIn struct {
	Cluster  string `json:"cluster" description:"Cluster name"`
	Service  string `json:"service" description:"Service name"`
	Replicas uint64 `json:"replicas" description:"Target replica count (0 stops the service; requires confirm=true)"`
	Confirm  bool   `json:"confirm,omitempty" description:"Must be true when replicas=0"`
}

type serviceRemoveIn struct {
	Cluster string `json:"cluster" description:"Cluster name"`
	Service string `json:"service" description:"Service name to delete"`
	Confirm bool   `json:"confirm,omitempty" description:"Must be true (deletes the service and its tasks)"`
}

type serviceLogsIn struct {
	Cluster string `json:"cluster" description:"Cluster name"`
	Service string `json:"service" description:"Service name"`
	Tail    int    `json:"tail,omitempty" description:"Recent lines to return (default 200, max 1000)"`
	Since   string `json:"since,omitempty" description:"Only logs newer than this (duration like 10m, or RFC3339)"`
}

type serviceOpIn struct {
	Cluster string `json:"cluster" description:"Cluster name"`
	OpID    string `json:"op_id" description:"Operation id returned by service_deploy/update/scale/remove/restart"`
}

type serviceAuditIn struct {
	Cluster string `json:"cluster" description:"Cluster name"`
	Limit   int    `json:"limit,omitempty" description:"Max entries (default 20)"`
}

type serviceDiffOut struct {
	Drifted bool             `json:"drifted"`
	Count   int              `json:"count"`
	Entries []workerproxy.DiffEntry `json:"entries,omitempty"`
	Hint    string           `json:"hint,omitempty"`
}

type serviceAdoptOut struct {
	Cluster  string `json:"cluster"`
	Service  string `json:"service"`
	Adopted  bool   `json:"adopted"`
	Previous string `json:"previous_snapshot_time,omitempty"`
	Hint     string `json:"hint,omitempty"`
}

type opOut struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Service  string   `json:"service"`
	Status   string   `json:"status"`
	Error    string   `json:"error,omitempty"`
	Steps    []string `json:"steps,omitempty"`
	Replicas uint64   `json:"replicas,omitempty"`
	Hint     string   `json:"hint,omitempty"`
}

func toOpOut(op workerproxy.Operation) opOut {
	return opOut{
		ID: op.ID, Type: op.Type, Service: op.Service, Status: string(op.Status),
		Error: op.Error, Steps: op.Steps, Replicas: op.Replicas,
		Hint: deployHint,
	}
}

type workloadOut struct {
	Name     string                    `json:"name"`
	Image    string                    `json:"image,omitempty"`
	Mode     string                    `json:"mode,omitempty"`
	Replica  string                    `json:"replica,omitempty"`
	Running  uint64                    `json:"running,omitempty"`
	Desired  uint64                    `json:"desired,omitempty"`
	Ports    []workerproxy.PortMapping `json:"ports,omitempty"`
	Category string                    `json:"category,omitempty"`
}

type serviceListOut struct {
	Items []workloadOut `json:"items"`
}

type serviceDetailOut struct {
	workloadOut
	Tasks   []workerproxy.TaskView `json:"tasks,omitempty"`
	Healthy int                    `json:"healthy"`
	Config  string                 `json:"config,omitempty"`
	Hint    string                 `json:"hint,omitempty"`
}

type serviceLogsOut struct {
	Lines string `json:"lines"`
}

type serviceAuditOut struct {
	// Items 必须是对象数组：这里曾用 json.RawMessage，go-sdk 据此生成的输出
	// schema 把 items 描述成整数数组，真实记录（对象数组）过不了服务端输出
	// 校验，工具整体不可用。
	Items []workerproxy.AuditEntry `json:"items"`
}

func toWorkloadOut(w workerproxy.Workload) workloadOut {
	return workloadOut{
		Name: w.Name, Image: w.Image, Mode: w.Mode, Replica: w.Replica,
		Running: w.Running, Desired: w.Desired, Ports: w.Ports,
		Category: store.NormalizeCategory(w.Labels["category"]),
	}
}

func (h *Handler) registerServiceTools(s *mcp.Server) {
	// service_list
	addTool(h, s, &mcp.Tool{
		Name:        "service_list",
		Description: "List swarm services in a cluster with image and replica status.",
	}, readCluster(h, "service_list",
		func(in clusterServiceIn) string { return in.Cluster },
		func(ctx context.Context, in clusterServiceIn) (serviceListOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return serviceListOut{}, err
			}
			items, err := cli.ListWorkloads(ctx, in.Label)
			if err != nil {
				return serviceListOut{}, err
			}
			out := make([]workloadOut, 0, len(items))
			for _, w := range items {
				out = append(out, toWorkloadOut(w))
			}
			return serviceListOut{Items: out}, nil
		}))

	// service_get
	addTool(h, s, &mcp.Tool{
		Name:        "service_get",
		Description: "Get one service: tasks, health counts, ports, and the current config snapshot (use it as the base for service_update).",
	}, readCluster(h, "service_get",
		func(in clusterServiceNameIn) string { return in.Cluster },
		func(ctx context.Context, in clusterServiceNameIn) (serviceDetailOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return serviceDetailOut{}, err
			}
			d, err := cli.GetWorkload(ctx, in.Service)
			if err != nil {
				return serviceDetailOut{}, err
			}
			if sc, _ := h.deps.Clusters.ServiceConfig(in.Cluster, in.Service); sc != nil {
				d.Config = sc.Config
			}
			out := serviceDetailOut{
				workloadOut: toWorkloadOut(d.Workload),
				Tasks:       d.Tasks,
				Healthy:     d.Healthy,
				Config:      truncStr(d.Config),
				Hint:        "to change the service, edit config and call service_update",
			}
			return out, nil
		}))

	// service_deploy
	addTool(h, s, &mcp.Tool{
		Name:        "service_deploy",
		Description: "Deploy a new service from a Worker config (YAML/JSON). Images built via build_submit are referenced as registry.opsguard/<name>:<tag>. Returns a pending operation; poll service_operation. Replicas/ports/env/image are fields of the config, not of this tool. Optional category sets the page '分类' column (service.labels.category).",
	}, auditedCluster(h, "service_deploy",
		func(in serviceDeployIn) string { return in.Cluster },
		func(in serviceDeployIn) map[string]string {
			return map[string]string{"cluster": in.Cluster, "config": in.Config}
		},
		func(ctx context.Context, in serviceDeployIn) (opOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return opOut{}, err
			}
			cfg := injectCategory(in.Config, in.Category)
			op, err := cli.Deploy(ctx, cfg)
			if err != nil {
				return opOut{}, err
			}
			if op.Service != "" {
				_ = h.deps.Clusters.SaveServiceConfig(in.Cluster, op.Service, cfg)
			}
			return toOpOut(op), nil
		}))

	// service_update
	addTool(h, s, &mcp.Tool{
		Name:        "service_update",
		Description: "Rolling-update a service with a new full config (get current via service_get.config, edit, submit). Returns a pending operation. Pass category to set/keep the page '分类' (service.labels.category); empty keeps what the config carries. A config without a monitoring block (or an empty one) leaves the service's registered monitoring untouched; to change or stop monitoring include the block (an explicit `enabled: false` turns it off).",
	}, auditedCluster(h, "service_update",
		func(in serviceUpdateIn) string { return in.Cluster },
		func(in serviceUpdateIn) map[string]string {
			return map[string]string{"cluster": in.Cluster, "service": in.Service, "config": in.Config}
		},
		func(ctx context.Context, in serviceUpdateIn) (opOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return opOut{}, err
			}
			cfg := injectCategory(in.Config, in.Category)
			op, err := cli.Update(ctx, in.Service, cfg)
			if err != nil {
				return opOut{}, err
			}
			_ = h.deps.Clusters.SaveServiceConfigPreservingMonitoring(in.Cluster, in.Service, cfg)
			return toOpOut(op), nil
		}))

	// service_scale
	addTool(h, s, &mcp.Tool{
		Name:        "service_scale",
		Description: "Scale a service to the given replica count. replicas=0 stops the service and requires confirm=true.",
	}, auditedCluster(h, "service_scale",
		func(in serviceScaleIn) string { return in.Cluster },
		func(in serviceScaleIn) map[string]string {
			return map[string]string{"cluster": in.Cluster, "service": in.Service, "replicas": strconv.FormatUint(in.Replicas, 10)}
		},
		func(ctx context.Context, in serviceScaleIn) (opOut, error) {
			if in.Replicas == 0 && !in.Confirm {
				return opOut{}, fmt.Errorf("scaling to 0 stops the service; restate this impact to the user and set confirm=true to proceed")
			}
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return opOut{}, err
			}
			op, err := cli.Scale(ctx, in.Service, in.Replicas)
			if err != nil {
				return opOut{}, err
			}
			return toOpOut(op), nil
		}))

	// service_restart
	addTool(h, s, &mcp.Tool{
		Name:        "service_restart",
		Description: "Force swarm to re-create a service's tasks (rolling restart). Use for stuck tasks or to reload the image tag digest.",
	}, auditedCluster(h, "service_restart",
		func(in clusterServiceNameIn) string { return in.Cluster },
		func(in clusterServiceNameIn) map[string]string {
			return map[string]string{"cluster": in.Cluster, "service": in.Service}
		},
		func(ctx context.Context, in clusterServiceNameIn) (opOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return opOut{}, err
			}
			op, err := cli.Restart(ctx, in.Service)
			if err != nil {
				return opOut{}, err
			}
			return toOpOut(op), nil
		}))

	// service_remove
	addTool(h, s, &mcp.Tool{
		Name:        "service_remove",
		Description: "Delete a service and its tasks. Destructive: requires confirm=true.",
	}, auditedCluster(h, "service_remove",
		func(in serviceRemoveIn) string { return in.Cluster },
		func(in serviceRemoveIn) map[string]string {
			return map[string]string{"cluster": in.Cluster, "service": in.Service}
		},
		func(ctx context.Context, in serviceRemoveIn) (opOut, error) {
			if !in.Confirm {
				return opOut{}, fmt.Errorf("removing service %q on cluster %q deletes it and all its tasks; "+
					"restate this impact to the user and set confirm=true to proceed", in.Service, in.Cluster)
			}
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return opOut{}, err
			}
			op, err := cli.Remove(ctx, in.Service)
			if err != nil {
				return opOut{}, err
			}
			_ = h.deps.Clusters.DeleteServiceConfig(in.Cluster, in.Service)
			return toOpOut(op), nil
		}))

	// service_logs
	addTool(h, s, &mcp.Tool{
		Name:        "service_logs",
		Description: "Recent log lines of a service (all tasks aggregated, one snapshot — not a stream).",
	}, readCluster(h, "service_logs",
		func(in serviceLogsIn) string { return in.Cluster },
		func(ctx context.Context, in serviceLogsIn) (serviceLogsOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return serviceLogsOut{}, err
			}
			tail := in.Tail
			if tail <= 0 {
				tail = 200
			}
			if tail > 1000 {
				tail = 1000
			}
			var lines []string
			err = cli.StreamLogs(ctx, in.Service, false, tail, in.Since, func(ll workerproxy.LogLine) bool {
				lines = append(lines, fmt.Sprintf("[%s/%s] %s", ll.TS, ll.Stream, ll.Line))
				return true
			})
			if err != nil {
				return serviceLogsOut{}, err
			}
			if lines == nil {
				lines = []string{"(no logs in range)"}
			}
			return serviceLogsOut{Lines: truncStr(joinLines(lines))}, nil
		}))

	// service_operation
	addTool(h, s, &mcp.Tool{
		Name:        "service_operation",
		Description: "Poll an async lifecycle operation (deploy/update/scale/restart/remove) until it reaches done|failed|partial|canceled.",
	}, readCluster(h, "service_operation",
		func(in serviceOpIn) string { return in.Cluster },
		func(ctx context.Context, in serviceOpIn) (opOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return opOut{}, err
			}
			op, err := cli.Operation(ctx, in.OpID)
			if err != nil {
				return opOut{}, err
			}
			return toOpOut(op), nil
		}))

	// service_diff
	addTool(h, s, &mcp.Tool{
		Name:        "service_diff",
		Description: "配置漂移检查：对比线上 spec 与配置库存量快照，逐字段输出差异。绕过控制台的 docker service update（应急修复）会造成漂移，下次控制台全量更新会丢失这些改动——先 diff 发现、再 adopt 收编。",
	}, readCluster(h, "service_diff",
		func(in clusterServiceNameIn) string { return in.Cluster },
		func(ctx context.Context, in clusterServiceNameIn) (serviceDiffOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return serviceDiffOut{}, err
			}
			sc, err := h.deps.Clusters.ServiceConfig(in.Cluster, in.Service)
			if err != nil {
				return serviceDiffOut{}, err
			}
			if sc == nil || sc.Config == "" {
				return serviceDiffOut{}, fmt.Errorf("service %q has no stored config snapshot on cluster %q (deployed outside the console?) — run service_adopt to rebase the store onto the live spec first", in.Service, in.Cluster)
			}
			res, err := cli.DiffConfig(ctx, in.Service, sc.Config)
			if err != nil {
				return serviceDiffOut{}, err
			}
			out := serviceDiffOut{Drifted: res.Drifted, Count: len(res.Entries), Entries: res.Entries}
			if res.Drifted {
				out.Hint = "drift detected: the next console full-spec update will overwrite the live-only changes; call service_adopt to rebase the stored config onto the live spec"
			}
			return out, nil
		}))

	// service_adopt
	addTool(h, s, &mcp.Tool{
		Name:        "service_adopt",
		Description: "配置收编：把线上 spec 反解后回灌配置库（覆盖存量快照），使 service_diff 清零。用于收编绕过控制台的应急变更（如 docker service update --host-add）。不触发服务滚动更新。只替换 service 块，快照里原有的 monitoring 块保留。",
	}, auditedCluster(h, "service_adopt",
		func(in clusterServiceNameIn) string { return in.Cluster },
		func(in clusterServiceNameIn) map[string]string {
			return map[string]string{"cluster": in.Cluster, "service": in.Service}
		},
		func(ctx context.Context, in clusterServiceNameIn) (serviceAdoptOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return serviceAdoptOut{}, err
			}
			d, err := cli.GetWorkload(ctx, in.Service)
			if err != nil {
				return serviceAdoptOut{}, err
			}
			if d.Config == "" {
				return serviceAdoptOut{}, fmt.Errorf("worker could not reverse-translate the live spec of %q; nothing to adopt", in.Service)
			}
			// 只替换 service 块：monitoring 只存在于配置库，沿用原快照里的
			prev, err := h.deps.Clusters.AdoptServiceConfig(in.Cluster, in.Service, d.Config)
			if err != nil {
				return serviceAdoptOut{}, err
			}
			previous := ""
			if !prev.IsZero() {
				previous = prev.Format(time.RFC3339)
			}
			return serviceAdoptOut{
				Cluster: in.Cluster, Service: in.Service, Adopted: true, Previous: previous,
				Hint: "stored config now matches the live spec; service_diff returns clean. Next console update starts from the adopted config.",
			}, nil
		}))

	// service_audit
	addTool(h, s, &mcp.Tool{
		Name:        "service_audit",
		Description: "Recent operation audit of the cluster's worker (deploy/update/scale/restart/remove/exec), newest first.",
	}, readCluster(h, "service_audit",
		func(in serviceAuditIn) string { return in.Cluster },
		func(ctx context.Context, in serviceAuditIn) (serviceAuditOut, error) {
			cli, err := h.workerClient(in.Cluster)
			if err != nil {
				return serviceAuditOut{}, err
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 20
			}
			entries, err := cli.AuditEntries(ctx, "", limit)
			if err != nil {
				return serviceAuditOut{}, err
			}
			return serviceAuditOut{Items: capAuditEntries(entries)}, nil
		}))
}

// capAuditEntries 结果体积防线：总量超限时从最旧的一头丢弃整条记录，保留的
// 每条都完整——按字节硬截会把 JSON 切坏，整个工具调用随之失败。记录按最新在先
// 返回，所以丢尾巴就是丢最旧的。
func capAuditEntries(entries []workerproxy.AuditEntry) []workerproxy.AuditEntry {
	const envelope = len(`{"items":[]}`) // 外层信封；[] 计入数组自身的方括号
	budget := maxResultBytes - envelope
	sizes := make([]int, len(entries))
	for i := range entries {
		b, err := json.Marshal(entries[i])
		if err != nil {
			sizes[i] = budget + 1 // 编不出来的记录直接算超限
			continue
		}
		sizes[i] = len(b)
	}
	total, n := 0, 0
	for n < len(entries) && total+sizes[n] <= budget {
		total += sizes[n] + 1 // 记录体 + 与前一条的逗号
		n++
	}
	return entries[:n]
}

// workerClient 按集群名取 Worker 客户端（service/diag 工具共用第一步）。
func (h *Handler) workerClient(clusterName string) (*workerproxy.Client, error) {
	if h.deps.Clusters == nil {
		return nil, fmt.Errorf("cluster service not initialized")
	}
	return h.deps.Clusters.WorkerClient(clusterName)
}

// injectCategory 把分类写入 config 的 service.labels.category，与页面部署
// 对话框提交前的 withCategory() 同语义（下拉是分类的权威来源）。用
// yaml.Node 原地改动，保留原 config 的键序与注释；category 为空或 config
// 解析失败时原样返回（解析失败交给 Worker 报常规校验错误，不在这里吞掉）。
func injectCategory(config, category string) string {
	category = strings.TrimSpace(category)
	if category == "" {
		return config
	}
	category = store.NormalizeCategory(category)
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(config), &doc); err != nil {
		return config
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return config
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return config
	}
	svc := nodeMapGet(root, "service")
	if svc == nil || svc.Kind != yaml.MappingNode {
		return config
	}
	labels := nodeMapGet(svc, "labels")
	switch {
	case labels == nil:
		labels = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		svc.Content = append(svc.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "labels"}, labels)
	case labels.Kind != yaml.MappingNode:
		return config // labels 不是映射，原样下发交 Worker 校验
	}
	nodeMapSet(labels, "category", category)
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return config
	}
	return string(out)
}

// nodeMapGet 返回映射节点里 key 对应的值节点；无此 key 返回 nil。
func nodeMapGet(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// nodeMapSet 在映射节点里设置 key=val（存在则覆盖，不存在则追加）。
func nodeMapSet(m *yaml.Node, key, val string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			v := m.Content[i+1]
			v.Kind, v.Tag, v.Value, v.Content = yaml.ScalarNode, "!!str", val, nil
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: val})
}

// formatTime 时间统一 RFC3339（空值空串）。
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/cluster"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/workerproxy"
)

// --- 工作负载（经 Worker 编排，代理到目标集群 Worker） ---

// workerClient 取目标集群的 Worker 客户端。
func (h *Handlers) workerClient(c *gin.Context) (*workerproxy.Client, bool) {
	if h.clusters == nil {
		fail(c, http.StatusServiceUnavailable, "cluster service not initialized")
		return nil, false
	}
	cli, err := h.clusters.WorkerClient(c.Param("name"))
	if err != nil {
		var nf cluster.ErrNotFound
		if errors.As(err, &nf) {
			fail(c, http.StatusNotFound, nf.Error())
			return nil, false
		}
		fail(c, http.StatusInternalServerError, "worker client: "+err.Error())
		return nil, false
	}
	return cli, true
}

// proxyErr 把 Worker 代理错误归一为 HTTP 状态码。
func proxyErr(c *gin.Context, action string, err error) {
	var ue *workerproxy.ErrUnreachable
	if errors.As(err, &ue) {
		if ue.Status >= 400 && ue.Status < 500 {
			fail(c, ue.Status, fmt.Sprintf("%s: %s", action, err.Error()))
			return
		}
		fail(c, http.StatusBadGateway, fmt.Sprintf("%s: %s", action, err.Error()))
		return
	}
	fail(c, http.StatusInternalServerError, fmt.Sprintf("%s: %s", action, err.Error()))
}

// ListWorkloads godoc: GET /api/v1/clusters/:name/workloads
func (h *Handlers) ListWorkloads(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	items, err := cli.ListWorkloads(c.Request.Context(), c.Query("label"))
	if err != nil {
		proxyErr(c, "list workloads", err)
		return
	}
	ok(c, http.StatusOK, gin.H{"items": items})
}

// GetWorkload godoc: GET /api/v1/clusters/:name/workloads/:service
// 服务详情（tasks + 健康），并附编辑预填配置（config）：优先用 Worker 反解
// 的线上 spec，保证"保存不改内容"是 no-op 且不会回滚线上版本；仅反解失败
// （特殊 spec）时回退到最近一次部署/更新的文本快照。
//
// 反解结果不承载监控（以 `monitoring: {}` 结尾），预填再补上配置库里生效的
// monitoring 块——配置快照里的优先，没有则取告警规则。否则编辑弹窗里看不到
// 已配置的监控，也无从改起。
func (h *Handlers) GetWorkload(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	clusterName, name := c.Param("name"), c.Param("service")
	detail, err := cli.GetWorkload(c.Request.Context(), name)
	if err != nil {
		proxyErr(c, "get workload", err)
		return
	}
	if sc, _ := h.clusters.ServiceConfig(clusterName, name); sc != nil {
		if detail.Config == "" {
			detail.Config = sc.Config
		} else {
			detail.Config = cluster.PreserveMonitoring(detail.Config, sc.Config)
		}
	}
	if h.ruleSvc != nil {
		detail.Config = h.ruleSvc.PrefillMonitoring(clusterName, name, detail.Config)
	}
	ok(c, http.StatusOK, detail)
}

// deployWorkloadRequest 部署/更新请求体（config 为 Worker YAML/JSON 配置）。
type deployWorkloadRequest struct {
	Config string `json:"config" binding:"required"`
}

// DeployWorkload godoc: POST /api/v1/clusters/:name/workloads
// 部署服务：config 下发到 Worker，返回异步操作（前端轮询 ops/:id）。
// 成功后保存配置快照（编辑预填用）。
func (h *Handlers) DeployWorkload(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	var req deployWorkloadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	op, err := cli.Deploy(c.Request.Context(), req.Config)
	if err != nil {
		proxyErr(c, "deploy", err)
		return
	}
	if op.Service != "" {
		_ = h.clusters.SaveServiceConfig(c.Param("name"), op.Service, req.Config)
	}
	ok(c, http.StatusAccepted, op)
}

// UpdateWorkload godoc: PUT /api/v1/clusters/:name/workloads/:service
// 更新服务配置（整体替换，语义同部署）：config 下发到 Worker 的 Update RPC，
// 成功后更新配置快照（config 没带 monitoring 时保留快照里原有的监控块）。
func (h *Handlers) UpdateWorkload(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	var req deployWorkloadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	name := c.Param("service")
	op, err := cli.Update(c.Request.Context(), name, req.Config)
	if err != nil {
		proxyErr(c, "update", err)
		return
	}
	_ = h.clusters.SaveServiceConfigPreservingMonitoring(c.Param("name"), name, req.Config)
	ok(c, http.StatusAccepted, op)
}

// ScaleWorkload godoc: POST /api/v1/clusters/:name/workloads/:service/scale
func (h *Handlers) ScaleWorkload(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	var body struct {
		Replicas uint64 `json:"replicas" binding:"required"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		fail(c, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	op, err := cli.Scale(c.Request.Context(), c.Param("service"), body.Replicas)
	if err != nil {
		proxyErr(c, "scale", err)
		return
	}
	ok(c, http.StatusAccepted, op)
}

// RestartWorkload godoc: POST /api/v1/clusters/:name/workloads/:service/restart
func (h *Handlers) RestartWorkload(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	op, err := cli.Restart(c.Request.Context(), c.Param("service"))
	if err != nil {
		proxyErr(c, "restart", err)
		return
	}
	ok(c, http.StatusAccepted, op)
}

// RemoveWorkload godoc: DELETE /api/v1/clusters/:name/workloads/:service
// 移除服务，成功后清理其配置快照。
func (h *Handlers) RemoveWorkload(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	name := c.Param("service")
	op, err := cli.Remove(c.Request.Context(), name)
	if err != nil {
		proxyErr(c, "remove", err)
		return
	}
	_ = h.clusters.DeleteServiceConfig(c.Param("name"), name)
	ok(c, http.StatusOK, op)
}

// GetWorkloadOperation godoc: GET /api/v1/clusters/:name/workloads/ops/:id
// 查询异步编排操作（部署/缩放/重启 的进度与终态）。
func (h *Handlers) GetWorkloadOperation(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	op, err := cli.Operation(c.Request.Context(), c.Param("id"))
	if err != nil {
		proxyErr(c, "get operation", err)
		return
	}
	ok(c, http.StatusOK, op)
}

// --- 配置漂移（diff / adopt，P0-4） ---

// GetWorkloadDrift godoc: GET /api/v1/clusters/:name/workloads/:service/drift
// 配置漂移检查：Worker 反解线上 spec，与配置库存量快照逐字段比对。
// 无存量快照（服务由外部创建）返回 404，提示先 adopt。
func (h *Handlers) GetWorkloadDrift(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	cluster, name := c.Param("name"), c.Param("service")
	sc, err := h.clusters.ServiceConfig(cluster, name)
	if err != nil {
		fail(c, http.StatusInternalServerError, "service config: "+err.Error())
		return
	}
	if sc == nil || sc.Config == "" {
		fail(c, http.StatusNotFound, "服务 "+name+" 无配置存量快照（可能由控制台之外创建），请先执行 adopt 收编")
		return
	}
	res, err := cli.DiffConfig(c.Request.Context(), name, sc.Config)
	if err != nil {
		proxyErr(c, "drift check", err)
		return
	}
	ok(c, http.StatusOK, res)
}

// AdoptWorkload godoc: POST /api/v1/clusters/:name/workloads/:service/adopt
// 配置收编：线上 spec 反解回灌配置库（覆盖存量快照），diff 清零。不触发滚动。
// 快照里原有的 monitoring 块保留——swarm spec 不承载监控，反解结果里没有它。
func (h *Handlers) AdoptWorkload(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	cluster, name := c.Param("name"), c.Param("service")
	d, err := cli.GetWorkload(c.Request.Context(), name)
	if err != nil {
		proxyErr(c, "get workload", err)
		return
	}
	if d.Config == "" {
		fail(c, http.StatusConflict, "Worker 无法反解服务 "+name+" 的线上 spec，无法收编")
		return
	}
	if _, err := h.clusters.AdoptServiceConfig(cluster, name, d.Config); err != nil {
		fail(c, http.StatusInternalServerError, "save adopted config: "+err.Error())
		return
	}
	ok(c, http.StatusOK, gin.H{"cluster": cluster, "service": name, "adopted": true})
}

// --- 镜像分发（tag 滚动更新第一阶段：先分发、后切换） ---

// distributeImageRequest 镜像预分发请求体。image 与 tag 二选一：
// tag 由服务当前镜像引用换算（替换 tag 段；引用不带 registry host 时补集群
// relay_addr 前缀）；image 直接下发完整引用。
type distributeImageRequest struct {
	Image string `json:"image"`
	Tag   string `json:"tag"`
	// AllNodes true = 分发到全部就绪节点（global 服务/worker 自更新用）；
	// 默认只分发到当前运行该服务任务的节点。
	AllNodes bool `json:"all_nodes"`
}

// DistributeWorkloadImage godoc: POST /api/v1/clusters/:name/workloads/:service/distribute
// 预分发镜像：把目标 tag 的镜像预拉到滚动切换将落地的节点（worker 侧经隧道
// 逐节点 docker pull，中继 blob 缓存保证只过一次隧道）。分发完成后服务切换
// 从本地镜像起任务，与隧道状态解耦。返回异步操作（轮询 ops/:id）。
func (h *Handlers) DistributeWorkloadImage(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	var req distributeImageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	name := c.Param("service")
	ref := req.Image
	if ref == "" {
		if req.Tag == "" {
			fail(c, http.StatusBadRequest, "image or tag is required")
			return
		}
		detail, err := cli.GetWorkload(c.Request.Context(), name)
		if err != nil {
			proxyErr(c, "get workload", err)
			return
		}
		relay := ""
		if cl, err := h.clusters.GetStatic(c.Param("name")); err == nil && cl != nil {
			relay = relayAddrOf(cl)
		}
		ref, err = imageWithTag(detail.Image, req.Tag, relay)
		if err != nil {
			fail(c, http.StatusBadRequest, err.Error())
			return
		}
	}
	op, err := cli.DistributeImage(c.Request.Context(), ref, name, req.AllNodes)
	if err != nil {
		proxyErr(c, "distribute image", err)
		return
	}
	ok(c, http.StatusAccepted, op)
}

// relayAddrOf 返回集群的镜像中继端点：显式 relay_addr 优先；留空时回退为
// WorkerHTTPURL 的 host:port——中继 /v2 挂在 manager 角色 Worker 的 HTTP
// 端口上，当前所有部署形态下中继点就是它。两者都空返回空串（调用方报错）。
func relayAddrOf(c *store.Cluster) string {
	if c == nil {
		return ""
	}
	if c.RelayAddr != "" {
		return c.RelayAddr
	}
	return hostPortOf(c.WorkerHTTPURL)
}

// hostPortOf 从 http(s)://host:port 形式的 URL 取 host:port；解析失败返回空串。
func hostPortOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

// imageWithTag 把镜像引用的 tag 段替换为 newTag：以最后一个 '/' 为界，
// host:port 不参与换算；引用不带 registry host 时补 relay 前缀（relay 为空
// 报错——裸名会拉到 Docker Hub）。无 tag 段则追加。
func imageWithTag(image, newTag, relay string) (string, error) {
	if image == "" {
		return "", fmt.Errorf("service has no current image; pass an explicit image reference")
	}
	repo := image
	hasHost := strings.Contains(image, "/")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		repo = image[:i]
	}
	if !hasHost {
		if relay == "" {
			return "", fmt.Errorf("image %q has no registry prefix; configure the cluster relay address (relay_addr) or pass an explicit image", image)
		}
		repo = strings.TrimRight(relay, "/") + "/" + repo
	}
	return repo + ":" + newTag, nil
}

// StreamWorkloadLogs godoc: GET /api/v1/clusters/:name/workloads/:service/logs
// SSE 透传 Worker 日志流（follow 可选；数据格式 data: {"ts","stream","line"}）。
func (h *Handlers) StreamWorkloadLogs(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	follow := c.Query("follow") == "true"
	tail, _ := strconv.Atoi(c.Query("tail"))

	fl, ok := c.Writer.(http.Flusher)
	if !ok {
		fail(c, http.StatusInternalServerError, "streaming not supported")
		return
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	err := cli.StreamLogs(c.Request.Context(), c.Param("service"), follow, tail, c.Query("since"),
		func(ll workerproxy.LogLine) bool {
			fmt.Fprintf(c.Writer, "data: %s\n\n", mustJSON(ll))
			fl.Flush()
			return true
		})
	if err != nil {
		var ue *workerproxy.ErrUnreachable
		if errors.As(err, &ue) && ue.Status == http.StatusNotFound {
			fmt.Fprintf(c.Writer, "event: error\ndata: {\"message\": %q}\n\n", "service not found")
			fl.Flush()
			return
		}
		fmt.Fprintf(c.Writer, "event: error\ndata: {\"message\": %q}\n\n", err.Error())
		fl.Flush()
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":"marshal failed"}`
	}
	return string(b)
}

// --- 监控事件 / 审计（经 Worker /api/v1/events、/api/v1/audit） ---

// ListEvents godoc: GET /api/v1/clusters/:name/events?service=&type=&limit=&after_seq=
// after_seq 为倒序分页游标：返回 seq < after_seq 的更早一页（0 = 最新一页）。
func (h *Handlers) ListEvents(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	afterSeq, _ := strconv.ParseInt(c.Query("after_seq"), 10, 64)
	items, err := cli.Events(c.Request.Context(), c.Query("service"), c.Query("type"), afterSeq, limit)
	if err != nil {
		proxyErr(c, "list events", err)
		return
	}
	ok(c, http.StatusOK, gin.H{"items": items})
}

// ListAudit godoc: GET /api/v1/clusters/:name/audit
func (h *Handlers) ListAudit(c *gin.Context) {
	cli, got := h.workerClient(c)
	if !got {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	items, err := cli.Audit(c.Request.Context(), c.Query("action"), limit)
	if err != nil {
		proxyErr(c, "list audit", err)
		return
	}
	ok(c, http.StatusOK, gin.H{"items": items})
}

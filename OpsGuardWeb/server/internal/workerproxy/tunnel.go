package workerproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/workerproxy/pb"
	"google.golang.org/grpc/metadata"
)

// ErrTunnelUnhealthy 表示池内流连续「刚建立就结束」。这几乎总是底层
// TCP/HTTP2 连接已被中间设备判死却仍被伪装成健康（h2 应用层代理在后端腿死亡
// 后代答 PING，见 docs 镜像隧道中继方案.md §12.1）——在这条连接上重开流永远
// 不会成功，唯一出路是丢弃整个 grpc.Conn 重建（等价于人工重启 server，但只
// 影响这一个集群）。
var ErrTunnelUnhealthy = errors.New("tunnel streams keep failing immediately; underlying connection looks dead")

const (
	// unhealthyStreamLifetime 是一条流「刚建立就结束」的判定阈值。正常流的生命
	// 周期是整个集群的存活期（小时级），秒级结束只可能是连接坏了。
	unhealthyStreamLifetime = 5 * time.Second
	// unhealthyStreamStreak 是判定底层连接不可用所需的连续次数。取 3 是为了让
	// 偶发的单次抖动（worker 滚动重启等）不触发连接重建。
	unhealthyStreamStreak = 3

	// watchdogMaxFails 是判定连接已死所需的连续 Ping 失败次数。
	watchdogMaxFails = 2
	// watchdogStaleStreak 是判定池子已失效所需的连续「Worker 报告的活流数少
	// 于本端握着的流数」次数。取 2 与 Ping 失败判定对齐：流刚开出来还没到达
	// Worker 的一瞬，以及 Worker 侧探活拆掉一条流到本端重开之间，都是会自行
	// 收敛的短暂不一致，不该触发重建。
	watchdogStaleStreak = 2
)

var (
	// watchdogInterval 是连接级活性探测周期，watchdogTimeout 是单次 Ping 的
	// 超时。声明为变量只为让测试能缩短周期。
	watchdogInterval = 30 * time.Second
	watchdogTimeout  = 5 * time.Second
)

// tunnelChunkSize 是每条响应帧的最大 body 字节数。响应体 ≤ chunkSize 时按
// 单帧回(旧 worker 不识别分片字段也兼容);更大 body 拆多帧,末帧 chunk_eof=true。
// 2MiB 远低于 gRPC 消息上限,旧端可按原样收单帧。
const tunnelChunkSize = 2 << 20

// defaultTunnelConcurrency is the number of bidi Tunnel streams the management
// server opens per worker when RelayConfig.TunnelConcurrency is unset. Each
// stream serves one request at a time, so this many requests can be in flight
// concurrently, each on its own HTTP/2 flow-control window. Must match the
// worker's defaultTunnelPoolSize (both driven by OPSGUARD_TUNNEL_POOL).
const defaultTunnelConcurrency = 16

// RelayConfig 隧道中继策略:路径白名单 + 内嵌 registry 的 basic 凭据 + 隧道并发。
type RelayConfig struct {
	// AllowExtraPaths 额外的允许前缀(默认白名单:IdP 端点 + /v2 镜像仓库)。
	AllowExtraPaths []string
	// RegistryUser / RegistryPass 内嵌 OCI 仓库带 basic auth 时代持的账号;
	// 集群侧 dockerd 始终匿名访问本地中继点,由本侧代持注入。
	RegistryUser string
	RegistryPass string
	// TunnelConcurrency 是向 worker 打开的并发 Tunnel bidi 流数量(隧道池大小)。
	// 每条流同一时刻只服务一个请求,故该值决定可并发中继的请求数,每条流独占
	// 一个 HTTP/2 流控窗口。0(未设置)走 defaultTunnelConcurrency。必须与
	// worker 侧 OPSGUARD_TUNNEL_POOL 一致。
	TunnelConcurrency int
}

// allowedPath 判定隧道转发白名单。非白名单路径一律 403——防止集群内主体
// 把隧道当任意 HTTP 代理打到管理端本机(含管理 API)。
func allowedPath(p string, relay RelayConfig) bool {
	if p == "/.well-known/openid-configuration" || strings.HasPrefix(p, "/api/v1/idp/") {
		return true
	}
	if p == "/v2" || strings.HasPrefix(p, "/v2/") {
		return true
	}
	for _, prefix := range relay.AllowExtraPaths {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// ServeTunnel opens a POOL of reverse tunnel bidi streams to the Worker and
// keeps them open for the cluster's lifetime. Each stream (runOneTunnelStream)
// is independent: it serves one forwarded HTTP request at a time, proxies it to
// this management server's local IdP / embedded OCI registry at localBase, and
// streams the response back over the same stream. A stream that ends (transport
// error, worker restart, poisoned-by-abort) is reopened independently of the
// others, so one bad transfer doesn't take the whole tunnel down.
//
// Opening N streams (rather than the old single shared stream) gives each
// in-flight request its own HTTP/2 flow-control window and recv loop — that,
// plus the raised flow-control windows on the gRPC client/server, is what
// removes the throughput ceiling. Blocks until ctx is canceled.
func (c *Client) ServeTunnel(ctx context.Context, localBase string, relay RelayConfig, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	if c.stub == nil {
		return &ErrUnreachable{URL: c.target, Err: fmt.Errorf("grpc client not initialized")}
	}
	n := relay.TunnelConcurrency
	if n <= 0 {
		n = defaultTunnelConcurrency
	}

	// IdP responses are small JSON — 15s covers them. Registry pulls/pushes
	// carry multi-hundred-MB blobs and must not be cut by a fixed deadline;
	// their lifetime is bound to the stream context instead.
	hcIdp := &http.Client{Timeout: 15 * time.Second}
	hcRegistry := &http.Client{}

	log.Info("tunnel pool starting", "target", c.target, "streams", n)

	// poolCtx 是池级上下文：任一条流判定底层连接已死时取消它，让所有流一起
	// 退出、ServeTunnel 返回，上层（idptunnel.runWithReconnect）随即丢弃这个
	// Client 并新建 grpc.Conn——新 TCP 连接才能让网闸重建后端腿。
	poolCtx, poolCancel := context.WithCancel(ctx)
	defer poolCancel()
	var unhealthy atomic.Bool
	markUnhealthy := func() {
		if unhealthy.CompareAndSwap(false, true) {
			log.Warn("tunnel pool unhealthy, forcing connection rebuild", "target", c.target)
			poolCancel()
		}
	}

	// 连接级活性看护（见 watchdog 注释）。与 runOneTunnelStream 的「流秒断」
	// 判定互补：那条路只在流结束时才生效，而代理吞掉关闭信号时流永不结束。
	// open 记录本池当前握着的流数，供 watchdog 与 Worker 报告的池状态比对。
	var open atomic.Int32
	go c.watchdog(poolCtx, log, markUnhealthy, &open)

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.runOneTunnelStream(poolCtx, hcIdp, hcRegistry, localBase, relay, log, markUnhealthy, &open)
		}()
	}
	wg.Wait()
	log.Info("tunnel pool stopped", "target", c.target)
	if unhealthy.Load() {
		return ErrTunnelUnhealthy
	}
	return ctx.Err()
}

// runOneTunnelStream opens one bidi stream and serves requests on it until it
// ends, then reopens with exponential backoff. A stream that cannot be opened
// (worker unreachable) keeps retrying rather than killing the pool.
//
// Each stream gets its own cancellable context. When serveOneStream returns the
// context is canceled — this FULLY terminates the gRPC stream (CloseSend alone
// only half-closes the client→server direction, which the worker can't observe
// because it never reads a pooled stream until it borrows it for a relay). With
// the cancel, the worker's Tunnel handler sees ctx.Done() and revokes the dead
// stream from its pool; without it the stale stream stays borrowable and relay
// requests sent on it hang until the caller times out (the "context canceled"
// relay errors that accumulate over long uptime).
//
// open counts the streams this pool currently holds open (Tunnel returned and
// serveOneStream not yet back); the watchdog compares it with what the Worker
// reports in its pool.
func (c *Client) runOneTunnelStream(ctx context.Context, hcIdp, hcRegistry *http.Client, localBase string, relay RelayConfig, log *slog.Logger, onUnhealthy func(), open *atomic.Int32) {
	backoff := time.Second
	// fastFails 只统计「流建立成功、但活不过 unhealthyStreamLifetime」的次数。
	// Tunnel() 直接返回错误（worker 真不可达）不计入——那是网络/进程问题，该
	// 走退避重试而不是重建连接。
	fastFails := 0
	for {
		if ctx.Err() != nil {
			return
		}
		streamCtx, streamCancel := context.WithCancel(ctx)
		// gRPC bidi streams carry per-RPC metadata from the context; the auth
		// token must be attached here (unary RPCs do it in callCtx, but streams
		// open the context directly). Without it the Worker rejects with
		// Unauthenticated.
		if c.token != "" {
			streamCtx = metadata.AppendToOutgoingContext(streamCtx, "authorization", "Bearer "+c.token)
		}
		stream, err := c.stub.Tunnel(streamCtx)
		if err != nil {
			streamCancel()
			log.Warn("tunnel stream open failed, retrying", "target", c.target, "err", err)
		} else {
			open.Add(1)
			started := time.Now()
			err = c.serveOneStream(ctx, stream, hcIdp, hcRegistry, localBase, relay, log)
			open.Add(-1)
			_ = stream.CloseSend()
			streamCancel() // fully terminate so the worker revokes this stream from its pool
			if time.Since(started) < unhealthyStreamLifetime {
				fastFails++
			} else {
				fastFails = 0 // 活过阈值说明这条连接确实能通，重新计数
			}
			if err != nil && ctx.Err() == nil {
				log.Debug("tunnel stream ended, reopening", "target", c.target, "err", err)
			}
		}
		if fastFails >= unhealthyStreamStreak {
			log.Warn("tunnel stream keeps dying immediately, rebuilding connection",
				"target", c.target, "streak", fastFails)
			if onUnhealthy != nil {
				onUnhealthy()
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 10*time.Second {
			backoff *= 2
		}
	}
}

// watchdog 做 gRPC 连接级活性探测，专门覆盖 runOneTunnelStream 覆盖不到的
// 那一类故障：流「永不结束」。
//
// 2026-11-19 rc-internet 实况：worker 侧 gRPC keepalive（15s/5s）判死并关闭
// 连接，而网闸（h2 应用层代理）吞掉关闭信号、继续在前端腿代答 PING。于是
// server 侧 serveOneStream 永远阻塞在 Recv()，既不返回也不重连，池子静默卡死
// （worker attached=0 / revoked_total=16，server 20 分钟零日志，/v2/ 持续 502），
// 只有人工重启 server 才能恢复。runOneTunnelStream 的 fastFails 判定对此结构性
// 失明——它等的是「流结束得太快」，而这些流根本不结束。
//
// 这里用 unary Ping 而不是继续依赖 keepalive：代理能伪造 h2 PING/PONG，却造不
// 出 gRPC 业务响应。连续失败即判定连接已死 → 取消整池 → ServeTunnel 返回
// ErrTunnelUnhealthy → 上层丢弃 Client 重建 grpc.Conn（新 TCP 源端口，逼网闸重建
// 后端腿）。效果等价于「自动重启 server」，但只作用于该集群。
//
// Ping 成功并不等于池子可用（2026-11-29 rc-internet 实况）：worker 优雅停机
// 时连接收到 GOAWAY 进入 draining，池里的 16 条流留在旧连接上卡在 Recv()，
// 而新的 unary Ping 被 grpc 路由到新连接——worker 一起来 Ping 就恢复，看门狗
// 报「recovered」，worker 侧的池却一直是空的（attached=0），/v2/ 持续 502。
// 所以 Ping 通了之后还要对账：worker 在 Pong 里报告自己池里的活流数
// （tunnel_attached），连续 watchdogStaleStreak 次少于本端握着的流数（open）
// 同样判定池子失效 → markUnhealthy 重建。
func (c *Client) watchdog(ctx context.Context, log *slog.Logger, onUnhealthy func(), open *atomic.Int32) {
	t := time.NewTicker(watchdogInterval)
	defer t.Stop()
	fails, stale := 0, 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pingCtx, cancel := context.WithTimeout(ctx, watchdogTimeout)
		pong, err := c.pingPong(pingCtx)
		cancel()
		if err == nil {
			if fails > 0 {
				log.Info("tunnel watchdog recovered", "target", c.target, "prev_fails", fails)
			}
			fails = 0
			if poolIsStale(pong, open.Load()) {
				stale++
				log.Warn("tunnel pool stale: worker reports fewer live tunnel streams than this server holds open",
					"target", c.target, "open", open.Load(), "worker_attached", pong.GetTunnelAttached(), "streak", stale)
				if stale >= watchdogStaleStreak {
					onUnhealthy()
					return
				}
				continue
			}
			if stale > 0 {
				log.Info("tunnel pool consistent again", "target", c.target, "open", open.Load(), "worker_attached", pong.GetTunnelAttached())
			}
			stale = 0
			continue
		}
		if ctx.Err() != nil {
			return // 池已被取消，不是连接故障
		}
		fails++
		stale = 0
		log.Warn("tunnel watchdog ping failed", "target", c.target, "err", err, "streak", fails)
		if fails >= watchdogMaxFails {
			onUnhealthy()
			return
		}
	}
}

// poolIsStale 报告一次成功的 Ping 是否与池子的真实状态矛盾：worker 提供
// 隧道服务，却报告自己池里的活流数少于本端握着的流数。最尖锐的情形是本端
// 握着 16 条、worker 报 0——worker 在会代答心跳的 h2 代理后面重启过，本端的
// 流全卡死在旧连接上。旧 worker（Pong 没有隧道字段）或本端一条流都没开着时
// 无从矛盾，一律不判。
func poolIsStale(pong *pb.Pong, open int32) bool {
	return open > 0 && pong.GetTunnelEnabled() && pong.GetTunnelAttached() < open
}

// serveOneStream reads forwarded requests off one bidi stream and proxies each
// to the local IdP/registry, streaming the response back. One stream serves one
// request at a time (the worker borrows it exclusively per request), so there's
// no per-id demux and no concurrent Send on this stream — only this loop sends
// (via proxyOneStream/relayResponse); a request-body pump goroutine only Recvs.
// Returns (ending the stream) on a transport error or when a multi-frame
// request body wasn't fully consumed (a poisoned stream); runOneTunnelStream
// reopens a fresh one.
func (c *Client) serveOneStream(ctx context.Context, stream pb.ManagementService_TunnelClient, hcIdp, hcRegistry *http.Client, localBase string, relay RelayConfig, log *slog.Logger) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		frame, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				return fmt.Errorf("tunnel stream closed by worker")
			}
			return fmt.Errorf("tunnel recv: %w", err)
		}
		// Build the request body reader. A multi-frame request body is streamed
		// through an io.Pipe (pumpRequestBody recvs remaining frames and writes
		// them) so hundred-MB push layers never sit fully in memory.
		var (
			body io.Reader = bytes.NewReader(frame.Body)
			pump *bodyPump
		)
		if frame.GetReqChunked() && !frame.ChunkEof {
			// Multi-frame chunked request: first frame carries method/path/
			// headers + the first body chunk; the pump feeds the rest.
			pr, pw := io.Pipe()
			body = pr
			pump = &bodyPump{done: make(chan struct{})}
			go pumpRequestBody(stream, frame, pw, pump)
		}
		// proxyOneStream sends the response (success chunked or an error frame).
		proxyOneStream(stream, hcIdp, hcRegistry, localBase, relay, frame, body)
		if pump != nil {
			<-pump.done
			if !pump.consumed {
				// The reader gave up before EOF (worker aborted, or the local
				// registry rejected before consuming the body). Leftover body
				// frames may still be queued on this stream, so we can't safely
				// recv the next request on it — recycle the whole stream.
				return fmt.Errorf("request body not fully consumed; recycling stream")
			}
		}
	}
}

// bodyPump carries the request-body pump goroutine's completion state back to
// serveOneStream. consumed is set before done is closed, so reading it after
// <-done is race-free (channel close establishes happens-before).
type bodyPump struct {
	done     chan struct{}
	consumed bool
}

// pumpRequestBody drains the remaining chunked request-body frames (the first
// frame's body is already in first) into pw as the HTTP request body fed to the
// local registry. It exits when EOF is reached (consumed=true), when the reader
// stops draining (consumed=false — the request body wasn't fully consumed), or
// on a stream error (consumed=false).
func pumpRequestBody(stream pb.ManagementService_TunnelClient, first *pb.TunnelFrame, pw *io.PipeWriter, bp *bodyPump) {
	defer close(bp.done)
	defer pw.Close()
	if len(first.Body) > 0 {
		if _, err := pw.Write(first.Body); err != nil {
			return // reader gave up; body not fully consumed
		}
	}
	seq := first.ChunkSeq
	for {
		nf, err := stream.Recv()
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		if nf.ChunkSeq != seq+1 {
			pw.CloseWithError(fmt.Errorf("tunnel body: out-of-order chunk_seq %d (want %d)", nf.ChunkSeq, seq+1))
			return
		}
		if len(nf.Body) > 0 {
			if _, err := pw.Write(nf.Body); err != nil {
				return // reader stopped; body not fully consumed
			}
		}
		seq = nf.ChunkSeq
		if nf.ChunkEof {
			bp.consumed = true
			return
		}
	}
}

// proxyOneStream executes one tunneled HTTP request against the local
// IdP/registry and streams the response back as one or more frames (single
// frame when the body fits in tunnelChunkSize, chunked otherwise; every
// completed response carries chunk_eof=true so the worker can trust the flag).
// rd is the request body reader (a bytes.Reader for single-frame requests, or
// an io.PipeReader streaming a chunked push body). On any proxying failure it
// returns a single error frame so the worker can surface it to the caller
// (dockerd fails and retries).
func proxyOneStream(stream pb.ManagementService_TunnelClient, hcIdp, hcRegistry *http.Client, localBase string, relay RelayConfig, f *pb.TunnelFrame, rd io.Reader) {
	if !allowedPath(f.Path, relay) && f.Method != "" {
		_ = stream.Send(&pb.TunnelFrame{
			Id: f.Id, Status: http.StatusForbidden, ChunkEof: true,
			Error: "path not allowed by tunnel relay policy",
		})
		return
	}
	isRegistry := f.Path == "/v2" || strings.HasPrefix(f.Path, "/v2/")
	hc := hcIdp
	if isRegistry {
		hc = hcRegistry
	}

	req, err := http.NewRequestWithContext(stream.Context(), f.Method, strings.TrimRight(localBase, "/")+f.Path, rd)
	if err != nil {
		_ = stream.Send(&pb.TunnelFrame{Id: f.Id, Status: http.StatusBadGateway, ChunkEof: true, Error: "build request: " + err.Error()})
		return
	}
	for _, h := range f.Headers {
		req.Header.Add(h.Key, h.Value)
	}
	// Registry pull-through: authenticate server-side with the relay account so
	// in-cluster dockerd stays anonymous against the local relay endpoint.
	if isRegistry && relay.RegistryUser != "" {
		req.SetBasicAuth(relay.RegistryUser, relay.RegistryPass)
	}

	resp, err := hc.Do(req)
	if err != nil {
		_ = stream.Send(&pb.TunnelFrame{Id: f.Id, Status: http.StatusBadGateway, ChunkEof: true, Error: "proxy: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	relayResponse(stream, resp, f.Id)
}

// relayResponse streams resp back over the tunnel as one or more frames.
// Registry push responses carry an upload-session Location header; if the
// embedded registry ever returns an absolute URL (pointing at the management
// server's own host), it is rewritten to a path-only value so the caller
// (dockerd) resolves it against the relay endpoint it is talking to — the
// Location must stay inside the tunnel.
func relayResponse(stream pb.ManagementService_TunnelClient, resp *http.Response, id string) {
	headers := headerToPB(resp.Header)
	for _, h := range headers {
		if strings.EqualFold(h.Key, "Location") {
			h.Value = relativizeLocation(h.Value)
		}
	}
	buf := make([]byte, tunnelChunkSize)
	var (
		seq     int32
		first   = true
		sent    bool
		lastEof bool // 最后一条数据帧是否已带 chunk_eof
	)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			lastEof = rErr == io.EOF // 数据与 EOF 同帧到达是可能的,能省则省
			frame := &pb.TunnelFrame{
				Id:       id,
				Body:     buf[:n],
				ChunkSeq: seq,
				ChunkEof: lastEof,
			}
			if first {
				frame.Status = int32(resp.StatusCode)
				frame.Headers = headers
			}
			seq++
			first = false
			sent = true
			if err := stream.Send(frame); err != nil {
				// Stream gone (worker disconnected / server shutting down);
				// abort the upstream request via the stream context.
				return
			}
		}
		if rErr == io.EOF {
			if !sent {
				// Empty body (or HEAD): one frame carrying status+headers.
				_ = stream.Send(&pb.TunnelFrame{
					Id: id, Status: int32(resp.StatusCode), Headers: headers, ChunkEof: true,
				})
			} else if !lastEof {
				// 最后一段数据与 EOF 分帧到达:补一条空终止帧,worker 无需依赖
				// Content-Length 判断结束(旧 worker 也能识别 chunk_eof)。
				_ = stream.Send(&pb.TunnelFrame{Id: id, ChunkSeq: seq, ChunkEof: true})
			}
			return
		}
		if rErr != nil {
			_ = stream.Send(&pb.TunnelFrame{Id: id, ChunkSeq: seq, ChunkEof: true, Error: "proxy read: " + rErr.Error()})
			return
		}
	}
}

func headerToPB(h http.Header) []*pb.TunnelHeader {
	out := make([]*pb.TunnelHeader, 0, len(h))
	for k, vs := range h {
		for _, v := range vs {
			out = append(out, &pb.TunnelHeader{Key: k, Value: v})
		}
	}
	return out
}

// relativizeLocation converts an absolute Location URL into a path-only value
// (scheme/host dropped, path+query kept). Relative locations pass through.
func relativizeLocation(v string) string {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" {
		return v
	}
	return u.RequestURI()
}

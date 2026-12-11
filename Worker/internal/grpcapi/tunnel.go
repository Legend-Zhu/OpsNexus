package grpcapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/grpcapi/pb"
)

// defaultTunnelPoolSize is the number of bidi Tunnel streams the management
// server pre-opens to this worker. Each forwarded HTTP request borrows one
// stream exclusively, so N concurrent requests each get their own HTTP/2
// flow-control window and recv loop — no head-of-line blocking on a single
// shared stream. Must match the server side's RelayConfig.TunnelConcurrency.
const defaultTunnelPoolSize = 16

// TunnelManager owns a POOL of the reverse-tunnel bidi streams opened by the
// management server. The worker's local HTTP handlers — /idp-proxy/ (IdP) and
// /v2/ (registry image pull/push) — forward in-cluster HTTP requests through
// TunnelManager.RoundTrip / RoundTripStream.
//
// Pool model (replaces the old single-shared-stream multiplexer): each request
// borrows one stream for its lifetime and drives it directly — Send request
// frames, Recv response frames. One stream serves one request at a time, so
// there is no frame interleaving to guard against and no per-id demux: the
// entire sendMu / dispatch / pending / streams machinery is gone. N concurrent
// transfers get N independent HTTP/2 flow-control windows (each sized by the
// gRPC flow-control options in main.go), which is what removes the throughput
// ceiling the old single-stream design hit.
//
// Lifecycle: the management server opens up to poolSize Tunnel streams to this
// worker; each Tunnel handler invocation registers its stream into the pool and
// blocks for the stream's lifetime. A borrower that aborts mid-request (caller
// ctx canceled or a stream error) tears its stream down so the server's relay
// goroutine doesn't stall mid-send; a clean completion returns the stream to
// the pool for reuse. When a stream ends (teardown / server disconnect) the
// handler returns and the server reopens that slot.
type TunnelManager struct {
	log      *slog.Logger
	poolSize int

	mu     sync.Mutex
	idle   []*tunnelConn            // idle streams available for borrowing (uncapped — never drops an offer)
	live   map[*tunnelConn]struct{} // all attached streams (idle + in-flight); membership == alive
	closed bool
	notify chan struct{} // closed to wake blocked borrowers; replaced after each pool change
	done   chan struct{} // closed when Detach is called, waking all borrowers

	// 观测字段（仅统计，不参与调度）：
	revoked uint64    // 累计被回收的流数
	lastOK  time.Time // 最近一次成功中继（一次完整往返）的时间；零值=从未成功
}

// Health 是隧道池的一次快照，供 /healthz/tunnel 与巡检使用。
//
// 它存在的理由：从外部看「池空(attached=0)」与「池里全是僵尸流」完全同形
// ——两者都表现为 /v2/ 不通，但处置方式相反（前者等重连，后者要重建连接）。
// 有了 Attached/Idle/LastRelayOKAge 就能一眼分开，不必再靠 ss 数连接反推。
type Health struct {
	Attached       int    `json:"attached"`          // 已挂载的流数（handler 存活）
	Idle           int    `json:"idle"`              // 可直接借用的空闲流数（已剔除 idle 里的死条目）
	PoolSize       int    `json:"pool_size"`         // 配置的池大小
	RevokedTotal   uint64 `json:"revoked_total"`     // 累计回收的流数
	LastRelayOKAge int64  `json:"last_relay_ok_age"` // 距上次成功中继的秒数；-1=从未成功
	Closed         bool   `json:"closed"`            // 池是否已 Detach
}

// Health 返回当前隧道池快照。
//
// Idle 统计的是「活着且可直接借用」的流，而不是 idle 切片的长度：池设计上会
// 把已死的流留在 idle 里，等 borrow 时跳过（见 revoke 注释）。把死条目算作
// 空闲会让排障得出「池里有空闲流」的错误结论。
func (m *TunnelManager) Health() Health {
	m.mu.Lock()
	defer m.mu.Unlock()
	idleLive := 0
	for _, tc := range m.idle {
		if _, ok := m.live[tc]; ok {
			idleLive++
		}
	}
	h := Health{
		Attached:       len(m.live),
		Idle:           idleLive,
		PoolSize:       m.poolSize,
		RevokedTotal:   m.revoked,
		Closed:         m.closed,
		LastRelayOKAge: -1,
	}
	if !m.lastOK.IsZero() {
		h.LastRelayOKAge = int64(time.Since(m.lastOK).Seconds())
	}
	return h
}

// tunnelConn wraps one bidi Tunnel stream plus a cancel that tears it down.
type tunnelConn struct {
	stream pb.ManagementService_TunnelServer
	// cancel unblocks the owning Tunnel handler, which returns and thereby
	// closes the gRPC stream. Borrowers call it via teardown when they abort.
	cancel context.CancelFunc
}

// NewTunnelManager constructs a TunnelManager with the given pool size. poolSize
// <= 0 falls back to defaultTunnelPoolSize. No streams are attached until the
// management server opens Tunnel streams (served by Tunnel).
func NewTunnelManager(log *slog.Logger, poolSize int) *TunnelManager {
	if log == nil {
		log = slog.Default()
	}
	if poolSize <= 0 {
		poolSize = defaultTunnelPoolSize
	}
	return &TunnelManager{
		log:      log,
		poolSize: poolSize,
		live:     map[*tunnelConn]struct{}{},
		notify:   make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// wake closes the current notify channel (waking every blocked borrower) and
// substitutes a fresh one for the next pool change. Caller must hold m.mu.
func (m *TunnelManager) wake() {
	close(m.notify)
	m.notify = make(chan struct{})
}

// Tunnel implements the gRPC bidi handler. One invocation per stream the
// management server opens. It registers the stream into the pool (making it
// available to borrowers) and blocks until the stream ends — either the stream
// itself dies (server disconnect / transport error) or a borrower tears it down
// via cancel. On exit the stream is revoked from the live set.
func (m *TunnelManager) Tunnel(stream pb.ManagementService_TunnelServer) error {
	// Derive a cancellable context so borrowers can force this handler to
	// return (closing the stream) when they abort a request mid-flight.
	ctx, cancel := context.WithCancel(stream.Context())
	tc := &tunnelConn{stream: stream, cancel: cancel}
	m.offer(tc)
	defer m.revoke(tc)

	select {
	case <-ctx.Done():
	case <-m.done:
	}
	if err := stream.Context().Err(); err != nil {
		return err
	}
	return nil
}

// Available reports whether at least one tunnel stream is attached and the
// manager isn't shut down. (Idle vs. all-busy is not distinguished — a borrow
// may still block waiting for a stream to be released.)
func (m *TunnelManager) Available() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.closed && len(m.live) > 0
}

// StartProber 启动周期性应用层探活。这是 gRPC keepalive 的必要补充：
// keepalive 只验证「TCP/HTTP2 对端还在」，而 h2 应用层代理（网闸）在后端腿
// 死亡后会代答 PING（docs 镜像隧道中继方案.md §12.1 抓包实锤），于是连接在
// 传输层永远"健康"，池里的流却一个都送不到管理端——传输层探活对此结构性
// 失明。只有真正走一趟 /v2/ 才能证实链路可用。
//
// 探活失败时 RoundTrip 会 teardown 那条流（见其实现），worker 侧的 Tunnel
// handler 随之返回，管理端收到 EOF 后重开新流；管理端再据「新流是否同样秒断」
// 决定是否重建整个 gRPC 连接（workerproxy.ErrTunnelUnhealthy）。
func (m *TunnelManager) StartProber(ctx context.Context, interval, timeout time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-m.done:
				return
			case <-t.C:
			}
			if !m.Available() {
				continue
			}
			// GET /v2/ 是隧道白名单里最轻的端点（内嵌 registry 的版本探测）。
			if _, err := m.RoundTrip(http.MethodGet, "/v2/", nil, nil, timeout); err != nil {
				// 池全忙时 borrow 会等到超时——那不是链路故障，别误报成告警。
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					m.log.Debug("tunnel probe skipped (pool busy)", "err", err)
					continue
				}
				m.log.Warn("tunnel probe failed", "path", "/v2/", "err", err)
			}
		}
	}()
}

// offer registers a freshly attached stream as idle in the pool. The idle list
// is uncapped so a freshly-(re)connected server's streams are NEVER dropped
// even when stale streams from a previous connection still occupy the pool — a
// capped channel silently dropped new offers in exactly that window (server
// restart), clogging the pool with dead streams and hanging every relay.
func (m *TunnelManager) offer(tc *tunnelConn) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.live[tc] = struct{}{}
	m.idle = append(m.idle, tc)
	m.wake()
	m.mu.Unlock()
}

// revoke drops a stream from the live set. The stale entry stays in idle until
// a borrower skips it (liveness check); wake lets blocked borrowers re-evaluate
// (they fail fast once no live stream remains).
func (m *TunnelManager) revoke(tc *tunnelConn) {
	m.mu.Lock()
	delete(m.live, tc)
	m.revoked++
	live, idle, total := len(m.live), len(m.idle), m.revoked
	m.wake()
	m.mu.Unlock()
	// 打点理由：流被回收是「池空 / 中继卡死」排查的第一手线索。此前这里完全
	// 静默（docs 镜像隧道中继方案.md §12.1「无任何 WARN 日志」），排查只能靠
	// nsenter + ss 数连接年龄反推。
	m.log.Info("tunnel stream revoked", "live", live, "idle", idle, "revoked_total", total)
}

// borrow takes an idle stream from the pool, skipping any that died while
// queued. It fails fast when no live stream is attached (tunnel down);
// otherwise it blocks until a stream becomes idle or ctx/manager-close fires.
func (m *TunnelManager) borrow(ctx context.Context) (*tunnelConn, error) {
	for {
		m.mu.Lock()
		if m.closed || len(m.live) == 0 {
			m.mu.Unlock()
			return nil, errTunnelNotAttached
		}
		// Drain dead entries from the front of idle; return the first live one.
		// (idle is uncapped, so dead entries never block a live offer.)
		for len(m.idle) > 0 {
			tc := m.idle[0]
			m.idle = m.idle[1:]
			if _, alive := m.live[tc]; alive {
				m.mu.Unlock()
				return tc, nil
			}
		}
		notify := m.notify
		m.mu.Unlock()
		select {
		case <-notify:
			// pool changed (offer/release/revoke); re-scan.
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-m.done:
			return nil, errTunnelClosed
		}
	}
}

// release returns a healthy stream to the pool for reuse. Dead or
// manager-closed streams are discarded (their handlers will return on their
// own).
func (m *TunnelManager) release(tc *tunnelConn) {
	m.mu.Lock()
	_, alive := m.live[tc]
	if alive && !m.closed {
		m.idle = append(m.idle, tc)
		// 一次成功的完整往返（请求已送达并拿到响应）——lastOK 的唯一来源。
		m.lastOK = time.Now()
		m.wake()
	}
	m.mu.Unlock()
}

// teardown forces a borrowed stream's Tunnel handler to return, closing the
// stream. Used when a request aborts with an error so the server's relay
// goroutine gets an EOF (and reopens that slot) instead of blocking forever on
// a peer that stopped reading. No-op if the stream already ended.
func (m *TunnelManager) teardown(tc *tunnelConn) {
	tc.cancel()
}

// Detach shuts the pool down: current and future borrowers fail fast and
// attached stream handlers return. Called when the worker is stopping.
func (m *TunnelManager) Detach() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.wake()
	m.mu.Unlock()
	close(m.done)
	m.log.Info("tunnel pool detached")
}

var (
	errTunnelNotAttached = errors.New("tunnel not available (management server not connected)")
	errTunnelClosed      = errors.New("tunnel closed")
)

// RoundTrip forwards one HTTP request over an idle tunnel stream and waits for
// the paired response (or timeout). Returns the response frame, or an error if
// no tunnel is attached, the send fails, or the response does not arrive in
// time. Used by the IdP proxy (small bodies, single response frame).
func (m *TunnelManager) RoundTrip(method, path string, headers http.Header, body []byte, timeout time.Duration) (*pb.TunnelFrame, error) {
	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	tc, err := m.borrow(ctx)
	if err != nil {
		return nil, err
	}
	stream := tc.stream
	id := randomFrameID()
	if err := stream.Send(&pb.TunnelFrame{
		Id: id, Method: method, Path: path, Headers: headerToPB(headers), Body: body,
		ChunkEof: true, ReqChunked: true,
	}); err != nil {
		m.teardown(tc)
		return nil, fmt.Errorf("tunnel send: %w", err)
	}
	resp, err := recvFrame(ctx, stream)
	if err != nil {
		m.teardown(tc)
		return nil, fmt.Errorf("tunnel recv: %w", err)
	}
	// Error frame is a complete response; the stream is reusable.
	m.release(tc)
	if resp.Error != "" {
		return resp, fmt.Errorf("%s", resp.Error)
	}
	return resp, nil
}

// requestChunkSize 是隧道请求方向单帧 body 上限：push（blob 分块/镜像层）
// 的请求体较大，worker 把它切成 requestChunkSize 的帧流式发送，末帧
// chunk_eof=true；GET/HEAD 等无体请求仍是单帧（chunk_eof=true）。
const requestChunkSize = 2 << 20

// RoundTripStream forwards one HTTP request over an idle tunnel stream and
// returns the response status/headers plus a streaming body reader. The request
// body (io.Reader) is streamed as chunked request frames; the response is read
// back as chunked frames directly off the (exclusively borrowed) stream. Close
// on the returned reader returns the stream to the pool on a clean EOF, or
// tears it down on an abort/error so the server doesn't stall.
func (m *TunnelManager) RoundTripStream(ctx context.Context, method, path string, headers http.Header, body io.Reader) (int, http.Header, io.ReadCloser, error) {
	tc, err := m.borrow(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	stream := tc.stream
	id := randomFrameID()
	if err := m.sendFrames(stream, id, method, path, headers, body); err != nil {
		m.teardown(tc)
		return 0, nil, nil, fmt.Errorf("tunnel send: %w", err)
	}
	respFirst, err := recvFrame(ctx, stream)
	if err != nil {
		m.teardown(tc)
		return 0, nil, nil, fmt.Errorf("tunnel recv: %w", err)
	}
	status := int(respFirst.Status)
	respHeader := PBHeaderToHTTP(respFirst.Headers)
	if respFirst.Error != "" {
		// Error frame is a complete response; reuse the stream.
		m.release(tc)
		return status, respHeader, nil, fmt.Errorf("%s", respFirst.Error)
	}
	r := &tunnelStreamReader{
		mgr:    m,
		conn:   tc,
		stream: stream,
		ctx:    ctx,
		cl:     contentLengthOf(respHeader),
		buf:    respFirst.Body,
		eof:    respFirst.ChunkEof,
	}
	return status, respHeader, r, nil
}

// sendFrames streams one request's body as chunked frames on the exclusively
// borrowed stream. One stream serves one request at a time, so there's nothing
// to interleave with — no mutex needed (the old shared-stream design needed
// sendMu precisely because concurrent requests shared one stream).
func (m *TunnelManager) sendFrames(stream pb.ManagementService_TunnelServer, id, method, path string, headers http.Header, body io.Reader) error {
	if body == nil {
		body = bytes.NewReader(nil)
	}
	buf := make([]byte, requestChunkSize)
	seq := int32(0)
	first := true
	lastEof := false // whether the last emitted frame carried chunk_eof
	for {
		n, rErr := body.Read(buf)
		if n > 0 {
			lastEof = rErr == io.EOF // data and EOF can arrive in the same Read
			frame := &pb.TunnelFrame{
				Id:         id,
				Body:       buf[:n],
				ChunkSeq:   seq,
				ChunkEof:   lastEof,
				ReqChunked: true,
			}
			if first {
				frame.Method = method
				frame.Path = path
				frame.Headers = headerToPB(headers)
				first = false
			}
			seq++
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
		if rErr == io.EOF {
			if first {
				// Empty body: still emit one frame carrying method/path/headers.
				return stream.Send(&pb.TunnelFrame{
					Id: id, Method: method, Path: path, Headers: headerToPB(headers),
					ChunkEof: true, ReqChunked: true,
				})
			}
			if !lastEof {
				// Data and EOF arrived in separate Reads: append an empty
				// terminating frame so the server's pump sees chunk_eof.
				return stream.Send(&pb.TunnelFrame{Id: id, ChunkSeq: seq, ChunkEof: true, ReqChunked: true})
			}
			return nil
		}
		if rErr != nil {
			return fmt.Errorf("request body read: %w", rErr)
		}
		if n == 0 {
			continue // (0, nil) — transient; loop again.
		}
	}
}

// contentLengthOf returns the integer Content-Length of h, or -1 if absent.
func contentLengthOf(h http.Header) int64 {
	if v := h.Get("Content-Length"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return -1
}

// tunnelStreamReader is an io.ReadCloser over the response frames arriving on
// the borrowed stream. Read serves pending bytes of the current frame (or Recvs
// the next one) and reports io.EOF when the server sent chunk_eof or
// Content-Length is satisfied. Close releases the stream back to the pool on a
// clean EOF, or tears it down if the read was aborted (caller cancel / stream
// error) so the server-side relay goroutine doesn't block waiting on a peer
// that stopped draining.
type tunnelStreamReader struct {
	mgr       *TunnelManager
	conn      *tunnelConn
	stream    pb.ManagementService_TunnelServer
	ctx       context.Context
	cl        int64 // upstream Content-Length, -1 unknown
	received  int64
	eof       bool
	buf       []byte
	aborted   bool
	closeOnce sync.Once
}

func (r *tunnelStreamReader) Read(p []byte) (int, error) {
	for {
		if r.eof && len(r.buf) == 0 {
			return 0, io.EOF
		}
		if err := r.ctx.Err(); err != nil {
			r.aborted = true
			return 0, err
		}
		// Serve pending bytes of the current frame first.
		if len(r.buf) > 0 {
			n := copy(p, r.buf)
			r.buf = r.buf[n:]
			r.received += int64(n)
			if r.cl > 0 && r.received >= r.cl {
				r.eof = true
			}
			return n, nil
		}
		// Fetch the next frame directly off the stream (ctx-cancellable).
		f, err := recvFrame(r.ctx, r.stream)
		if err != nil {
			r.aborted = true
			return 0, err
		}
		if f.Error != "" {
			r.aborted = true
			r.eof = true
			return 0, fmt.Errorf("%s", f.Error)
		}
		r.buf = f.Body
		if f.ChunkEof {
			r.eof = true
		}
		// Content-Length short-circuit: old servers send a single frame
		// without the eof flag; stop once the advertised length is met.
		if r.cl > 0 && r.received+int64(len(f.Body)) >= r.cl {
			r.eof = true
		}
	}
}

func (r *tunnelStreamReader) Close() error {
	r.closeOnce.Do(func() {
		if r.aborted {
			r.mgr.teardown(r.conn)
		} else {
			r.mgr.release(r.conn)
		}
	})
	return nil
}

// recvFrame reads one frame from the stream, aborting early (returning the ctx
// error) if ctx fires before Recv returns. When ctx fires the stream is left
// with a pending Recv the caller must resolve by tearing the stream down (the
// resulting close makes the leaked Recv goroutine return).
func recvFrame(ctx context.Context, stream pb.ManagementService_TunnelServer) (*pb.TunnelFrame, error) {
	type recvResult struct {
		f   *pb.TunnelFrame
		err error
	}
	ch := make(chan recvResult, 1)
	go func() {
		f, err := stream.Recv()
		ch <- recvResult{f, err}
	}()
	select {
	case r := <-ch:
		return r.f, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// RoundTripHTTP is an idpproxy.TunnelSender-compatible adapter around
// RoundTrip: it forwards the request and unpacks the response frame into the
// raw (status, header, body) fields the HTTP handler expects.
func (m *TunnelManager) RoundTripHTTP(method, path string, headers http.Header, body []byte, timeout time.Duration) (int, http.Header, []byte, error) {
	resp, err := m.RoundTrip(method, path, headers, body, timeout)
	if err != nil && resp == nil {
		return 0, nil, nil, err
	}
	return int(resp.Status), PBHeaderToHTTP(resp.Headers), resp.Body, err
}

// headerToPB converts an http.Header to repeated TunnelHeader entries
// (one entry per value, preserving multi-valued headers).
func headerToPB(h http.Header) []*pb.TunnelHeader {
	out := make([]*pb.TunnelHeader, 0, len(h))
	for k, vs := range h {
		for _, v := range vs {
			out = append(out, &pb.TunnelHeader{Key: k, Value: v})
		}
	}
	return out
}

// PBHeaderToHTTP is the inverse, exported for the idpproxy handler.
func PBHeaderToHTTP(hs []*pb.TunnelHeader) http.Header {
	h := http.Header{}
	for _, h2 := range hs {
		h.Add(h2.Key, h2.Value)
	}
	return h
}

func randomFrameID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

package workerproxy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/workerproxy/pb"
	"google.golang.org/grpc"
)

// scriptedMgmtStub scripts the two RPCs the tunnel pool makes: Ping replies
// (keyed by call number) and Tunnel streams that never deliver a frame — the
// pool's normal idle state.
type scriptedMgmtStub struct {
	pb.ManagementServiceClient
	ping  func(call int) (*pb.Pong, error)
	calls atomic.Int32
}

func (s *scriptedMgmtStub) Ping(context.Context, *pb.Empty, ...grpc.CallOption) (*pb.Pong, error) {
	return s.ping(int(s.calls.Add(1)))
}

func (s *scriptedMgmtStub) Tunnel(ctx context.Context, _ ...grpc.CallOption) (pb.ManagementService_TunnelClient, error) {
	return &parkedTunnelStream{ctx: ctx}, nil
}

// parkedTunnelStream is an idle pooled stream: Recv blocks until the stream
// context ends, exactly like a stream whose far side went silent.
type parkedTunnelStream struct {
	pb.ManagementService_TunnelClient
	ctx context.Context
}

func (s *parkedTunnelStream) Recv() (*pb.TunnelFrame, error) {
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (s *parkedTunnelStream) CloseSend() error { return nil }

// shortWatchdog makes the watchdog tick every 10ms for the test's duration.
func shortWatchdog(t *testing.T) {
	t.Helper()
	oldInterval, oldTimeout := watchdogInterval, watchdogTimeout
	watchdogInterval, watchdogTimeout = 10*time.Millisecond, time.Second
	t.Cleanup(func() { watchdogInterval, watchdogTimeout = oldInterval, oldTimeout })
}

var testLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// runWatchdog starts a watchdog over the given Ping script and open count and
// returns a channel that receives when it calls onUnhealthy. The watchdog is
// stopped when the test ends.
func runWatchdog(t *testing.T, ping func(call int) (*pb.Pong, error), open int32) <-chan struct{} {
	t.Helper()
	var held atomic.Int32
	held.Store(open)
	rebuilt := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stub := &scriptedMgmtStub{ping: ping}
	go (&Client{target: "worker:9080", stub: stub}).watchdog(ctx, testLog, func() { rebuilt <- struct{}{} }, &held)
	return rebuilt
}

func TestPoolIsStale(t *testing.T) {
	cases := []struct {
		name  string
		pong  *pb.Pong
		open  int32
		stale bool
	}{
		{"worker holds every stream", &pb.Pong{TunnelEnabled: true, TunnelAttached: 16}, 16, false},
		{"worker restarted behind a proxy and holds none (2026-11-29)", &pb.Pong{TunnelEnabled: true}, 16, true},
		{"partly stuck", &pb.Pong{TunnelEnabled: true, TunnelAttached: 3}, 16, true},
		{"worker built before the fields existed", &pb.Pong{}, 16, false},
		{"nothing open on this side", &pb.Pong{TunnelEnabled: true}, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := poolIsStale(c.pong, c.open); got != c.stale {
				t.Fatalf("poolIsStale(%+v, open=%d) = %v, want %v", c.pong, c.open, got, c.stale)
			}
		})
	}
}

// TestWatchdogRebuildsPoolWorkerNoLongerHolds 是 2026-11-29 rc-internet 的回归：
// Ping 一直成功，但 worker 池里没有一条流、本端握着 16 条——连续两个周期对不上
// 就必须整池重建，而不是报 recovered 了事。
func TestWatchdogRebuildsPoolWorkerNoLongerHolds(t *testing.T) {
	shortWatchdog(t)
	rebuilt := runWatchdog(t, func(int) (*pb.Pong, error) {
		return &pb.Pong{Status: "ok", TunnelEnabled: true}, nil // tunnel_attached = 0
	}, 16)
	select {
	case <-rebuilt:
	case <-time.After(5 * time.Second):
		t.Fatal("watchdog never rebuilt a pool the worker no longer holds")
	}
}

// TestWatchdogToleratesConsistentPool 覆盖不该重建的情形：池子对得上、worker 不
// 提供隧道字段（旧版本）、本端一条流都没开着。
func TestWatchdogToleratesConsistentPool(t *testing.T) {
	cases := []struct {
		name string
		pong *pb.Pong
		open int32
	}{
		{"worker holds every stream", &pb.Pong{TunnelEnabled: true, TunnelAttached: 16}, 16},
		{"old worker without tunnel fields", &pb.Pong{}, 16},
		{"nothing open on this side", &pb.Pong{TunnelEnabled: true}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			shortWatchdog(t)
			pong := c.pong
			rebuilt := runWatchdog(t, func(int) (*pb.Pong, error) { return pong, nil }, c.open)
			select {
			case <-rebuilt:
				t.Fatal("watchdog rebuilt a pool it has no reason to doubt")
			case <-time.After(300 * time.Millisecond): // dozens of ticks
			}
		})
	}
}

// TestWatchdogRebuildsAfterConsecutivePingFailures 锁住原有判定：连续两次 Ping
// 失败才重建；一次失败后恢复不重建。
func TestWatchdogRebuildsAfterConsecutivePingFailures(t *testing.T) {
	down := errors.New("connection refused")

	t.Run("two failures in a row", func(t *testing.T) {
		shortWatchdog(t)
		rebuilt := runWatchdog(t, func(int) (*pb.Pong, error) { return nil, down }, 0)
		select {
		case <-rebuilt:
		case <-time.After(5 * time.Second):
			t.Fatal("watchdog never rebuilt after repeated ping failures")
		}
	})
	t.Run("one failure then recovery", func(t *testing.T) {
		shortWatchdog(t)
		rebuilt := runWatchdog(t, func(call int) (*pb.Pong, error) {
			if call == 1 {
				return nil, down
			}
			return &pb.Pong{TunnelEnabled: true, TunnelAttached: 16}, nil
		}, 16)
		select {
		case <-rebuilt:
			t.Fatal("a single ping failure followed by a consistent pool must not rebuild")
		case <-time.After(300 * time.Millisecond):
		}
	})
}

// TestRunOneTunnelStreamCountsOpenStreams 验证 open 的记账：流开出来计入、
// serveOneStream 返回时扣除；整池取消后每条停着的流都要返回，open 归零。
func TestRunOneTunnelStreamCountsOpenStreams(t *testing.T) {
	var open atomic.Int32
	var unhealthy atomic.Bool
	c := &Client{target: "worker:9080", stub: &scriptedMgmtStub{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.runOneTunnelStream(ctx, nil, nil, "http://127.0.0.1:1", RelayConfig{}, testLog,
				func() { unhealthy.Store(true) }, &open)
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for open.Load() != 3 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := open.Load(); got != 3 {
		t.Fatalf("open = %d after the streams were created, want 3", got)
	}

	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("parked streams did not return after the pool was cancelled")
	}
	if got := open.Load(); got != 0 {
		t.Fatalf("open = %d after the pool was cancelled, want 0", got)
	}
	if unhealthy.Load() {
		t.Fatal("cancelling the pool must not count as an unhealthy connection")
	}
}

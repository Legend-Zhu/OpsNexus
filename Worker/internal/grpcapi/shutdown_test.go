package grpcapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/grpcapi/pb"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/monitor"
)

// waitAttached polls until the condition holds (2s budget).
func waitAttached(t *testing.T, cond func() int32, want int32) int32 {
	t.Helper()
	var got int32
	for i := 0; i < 400; i++ {
		if got = cond(); got == want {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	return got
}

// TestPingReportsTunnelPool 验证 Ping 带上隧道池状态——管理端看门狗拿它和自己
// 握着的流数对账。2026-11-29 rc-internet：worker 重启后 Ping 一直通，池却是空的，
// 管理端 16 条流卡死在旧连接上无人察觉。
func TestPingReportsTunnelPool(t *testing.T) {
	f1, f2 := newFakeTunnelStream(), newFakeTunnelStream()
	m := startTunnel(t, f1)
	go func() { _ = m.Tunnel(f2) }()
	s := &Server{tunnel: m}
	attached := func() int32 {
		pong, err := s.Ping(context.Background(), nil)
		if err != nil || !pong.TunnelEnabled {
			t.Fatalf("ping = (%+v, %v), want tunnel_enabled", pong, err)
		}
		return pong.TunnelAttached
	}

	if got := waitAttached(t, attached, 2); got != 2 {
		t.Fatalf("tunnel_attached = %d, want 2 (two pooled streams)", got)
	}
	// A stream that goes away must drop out of the count right away.
	f1.cancel()
	if got := waitAttached(t, attached, 1); got != 1 {
		t.Fatalf("tunnel_attached after one stream left = %d, want 1", got)
	}

	// Node-role workers (no tunnel) leave the fields unset.
	if plain, _ := (&Server{}).Ping(context.Background(), nil); plain.TunnelEnabled || plain.TunnelAttached != 0 {
		t.Fatalf("a worker without a tunnel must not claim one: %+v", plain)
	}
}

// parkedEventStream 模拟管理端开好的一条订阅流：先送来起始游标，之后不再有
// 消息（ack 很少），Recv 一直停到流结束。
type parkedEventStream struct {
	pb.ManagementService_SubscribeEventsServer
	ctx   context.Context
	inbox chan *pb.SubscribeRequest
}

func (p *parkedEventStream) Context() context.Context { return p.ctx }

func (p *parkedEventStream) Recv() (*pb.SubscribeRequest, error) {
	select {
	case m := <-p.inbox:
		return m, nil
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	}
}

func (p *parkedEventStream) Send(*pb.MonitorEvent) error { return nil }

// TestShutdownEndsLongLivedStreams 验证 Shutdown 让只在对端断开时才返回的长连接
// handler 全部返回：订阅流随关断取消、隧道池 Detach。否则 GracefulStop 永远返回
// 不了，进程被 SIGKILL，隧道流留给内核收尾——网闸不会把这种关闭传到管理端。
func TestShutdownEndsLongLivedStreams(t *testing.T) {
	ev, err := monitor.NewEventStore(":memory:", nil)
	if err != nil {
		t.Fatalf("open event store: %v", err)
	}
	defer ev.Close()

	f := newFakeTunnelStream()
	m := startTunnel(t, f)
	s := &Server{tunnel: m, events: ev, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &parkedEventStream{ctx: ctx, inbox: make(chan *pb.SubscribeRequest, 1)}
	stream.inbox <- &pb.SubscribeRequest{AfterSeq: 0}

	done := make(chan error, 1)
	go func() { done <- s.SubscribeEvents(stream) }()

	select {
	case err := <-done:
		t.Fatalf("subscription returned before shutdown: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	s.Shutdown()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("subscription returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscription still parked after Shutdown")
	}
	if !m.Health().Closed {
		t.Fatal("Shutdown must detach the tunnel pool")
	}
	// 关停之后再来的订阅直接拒绝，不再停住等对端
	if err := s.SubscribeEvents(stream); !errors.Is(err, context.Canceled) {
		t.Fatalf("subscription after Shutdown returned %v, want context.Canceled", err)
	}
}

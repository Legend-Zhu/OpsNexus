// Package idptunnel owns the per-cluster reverse tunnels. For each registered
// cluster it opens (and reopens on disconnect) the server-initiated Tunnel
// bidi stream to that cluster's Worker, proxying the Worker's forwarded HTTP
// requests to this management server's local IdP and embedded OCI registry
// (/v2 image pulls). This avoids opening a reverse firewall hole from the
// cluster to the management plane.
//
// This mirrors ingest.Manager's lifecycle (Start seeds all clusters; Add/Remove
// follow cluster registry changes; Stop drains) but is simpler — there is no
// persistent cursor; a dropped tunnel simply loses in-flight frames (callers
// time out and retry) and the stream reopens cleanly.
package idptunnel

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/cluster"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/store"
	"gitee.com/legeosoft_legendzhu/OpsGuard/OpsGuardWeb/server/internal/workerproxy"
)

// Manager opens one reverse tunnel per registered cluster.
type Manager struct {
	clusterSvc *cluster.Service
	st         *store.Store
	localBase  string // loopback base of the management server, e.g. http://127.0.0.1:8080
	relay      workerproxy.RelayConfig
	log        *slog.Logger

	mu      sync.Mutex
	tunnels map[string]context.CancelFunc // cluster -> cancel
	wg      sync.WaitGroup
	rootCtx context.Context
}

// NewManager creates a reverse tunnel manager. localBase is the loopback base
// the management server uses to reach its own IdP/registry (same process/port);
// relay carries the path allowlist and the embedded-registry pull credentials.
func NewManager(clusterSvc *cluster.Service, st *store.Store, localBase string, relay workerproxy.RelayConfig, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{
		clusterSvc: clusterSvc,
		st:         st,
		localBase:  localBase,
		relay:      relay,
		log:        log,
		tunnels:    map[string]context.CancelFunc{},
	}
}

// Start opens tunnels for all currently-registered clusters.
func (m *Manager) Start(ctx context.Context) error {
	m.rootCtx = ctx
	clusters, err := m.st.ListClusters()
	if err != nil {
		return err
	}
	for _, c := range clusters {
		m.Add(c.Name)
	}
	return nil
}

// Add opens a tunnel for a cluster (no-op if already running).
func (m *Manager) Add(cluster string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tunnels[cluster]; ok {
		return
	}
	if m.rootCtx == nil {
		return
	}
	ctx, cancel := context.WithCancel(m.rootCtx)
	m.tunnels[cluster] = cancel
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.runWithReconnect(ctx, cluster)
		m.log.Info("idp tunnel stopped", "cluster", cluster)
	}()
	m.log.Info("idp tunnel started", "cluster", cluster)
}

// Remove closes a cluster's tunnel.
func (m *Manager) Remove(cluster string) {
	m.mu.Lock()
	cancel, ok := m.tunnels[cluster]
	if ok {
		delete(m.tunnels, cluster)
	}
	m.mu.Unlock()
	if ok {
		cancel()
	}
	m.log.Info("idp tunnel removed", "cluster", cluster)
}

// Stop cancels all tunnels and waits for them to drain.
func (m *Manager) Stop() {
	m.mu.Lock()
	for _, cancel := range m.tunnels {
		cancel()
	}
	m.tunnels = map[string]context.CancelFunc{}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		m.log.Warn("idp tunnel manager stop timed out")
	}
}

// runWithReconnect opens the tunnel stream and reopens it with exponential
// backoff when it ends (transport error, Worker restart, leader change). A
// tunnel that cannot be opened (e.g. Worker unreachable) simply keeps retrying
// rather than killing the manager.
func (m *Manager) runWithReconnect(ctx context.Context, cluster string) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		cli, err := m.clusterSvc.WorkerClient(cluster)
		if err != nil {
			m.log.Warn("tunnel: worker client unavailable, retrying", "cluster", cluster, "err", err)
		} else {
			err = cli.ServeTunnel(ctx, m.localBase, m.relay, m.log)
			cli.Close()
			// 连接级故障（流能建但立刻死）说明这条 grpc.Conn 已被中间设备判死
			// 却仍在代答心跳。上面 cli 已 Close，下一轮 WorkerClient 会新建一条
			// TCP 连接——等价于「重启 server 但只影响该集群」。此时不走退避，
			// 立即重连能把它变成秒级自愈。
			if errors.Is(err, workerproxy.ErrTunnelUnhealthy) {
				backoff = time.Second
				m.log.Warn("idp tunnel connection unhealthy, rebuilding grpc connection", "cluster", cluster)
			}
		}
		if ctx.Err() != nil {
			return
		}
		m.log.Info("idp tunnel stream ended, reconnecting", "cluster", cluster, "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

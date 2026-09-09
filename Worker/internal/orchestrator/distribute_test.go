package orchestrator

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// fakeDistributeDocker is a docker.Client fake for DistributeImage: only the
// methods the distribution path touches are real; the embedded nil interface
// panics on anything else (which would mean the path grew a new dependency).
type fakeDistributeDocker struct {
	docker.Client
	nodes  []docker.Node
	selfID string
	svc    docker.Service
	tasks  []docker.Task

	mu     sync.Mutex
	pulled []string // image refs pulled through the local engine
}

func (f *fakeDistributeDocker) Info(context.Context) (docker.Info, error) {
	return docker.Info{Swarm: docker.SwarmInfo{ControlAvailable: true}}, nil
}

func (f *fakeDistributeDocker) ListNodes(context.Context, docker.Filter) ([]docker.Node, error) {
	return f.nodes, nil
}

func (f *fakeDistributeDocker) SelfNode(context.Context) (docker.Node, error) {
	for _, n := range f.nodes {
		if n.ID == f.selfID {
			return n, nil
		}
	}
	return docker.Node{ID: f.selfID}, nil
}

func (f *fakeDistributeDocker) GetService(_ context.Context, _ string) (docker.Service, error) {
	return f.svc, nil
}

func (f *fakeDistributeDocker) ServiceTasks(context.Context, string) ([]docker.Task, error) {
	return f.tasks, nil
}

func (f *fakeDistributeDocker) ImagePull(_ context.Context, ref, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulled = append(f.pulled, ref)
	return nil
}

// nodePullServer fakes a node worker's POST /api/v1/local/images/pull,
// counting accepted pulls.
func nodePullServer(t *testing.T, pulls *int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/local/images/pull" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Image string `json:"image"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Image == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"image is required"}`))
			return
		}
		atomic.AddInt64(pulls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"node":"fake","image":"` + req.Image + `","ok":true}`))
	}))
}

func newNode(id, hostname, state, addr string) docker.Node {
	return docker.Node{
		ID:          id,
		Description: docker.NodeDescription{Hostname: hostname},
		Status:      docker.NodeStatus{State: state, Addr: addr},
	}
}

func waitForTerminalOp(t *testing.T, o *Orchestrator, id string) Operation {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if op, ok := o.GetOperation(id); ok {
			switch op.Status {
			case OpStatusHealthy, OpStatusDone, OpStatusPartial, OpStatusFailed:
				return op
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("operation did not reach a terminal state in time")
	return Operation{}
}

func TestDistributeImageServiceTargets(t *testing.T) {
	var remotePulls int64
	nodeSrv := nodePullServer(t, &remotePulls)
	defer nodeSrv.Close()
	remoteAddr := strings.TrimPrefix(nodeSrv.URL, "http://")

	fake := &fakeDistributeDocker{
		nodes: []docker.Node{
			newNode("n1", "manager-1", "ready", "10.0.0.1"),
			newNode("n2", "worker-1", "ready", remoteAddr),
			newNode("n3", "worker-2", "ready", "10.0.0.3"),
		},
		selfID: "n1",
		svc:    docker.Service{ID: "svc1"},
		tasks: []docker.Task{
			{ID: "t1", NodeID: "n1", DesiredState: "running"},
			{ID: "t2", NodeID: "n2", DesiredState: "running"},
		},
	}
	o := New(fake, NewOperationStore(100), nil)

	// n3 has no tasks → must not be pulled on.
	op, err := o.DistributeImage(context.Background(), "10.0.0.1:6060/app:1.2.8", "web", false)
	if err != nil {
		t.Fatalf("DistributeImage: %v", err)
	}
	final := waitForTerminalOp(t, o, op.ID)
	if final.Status != OpStatusDone {
		t.Fatalf("status = %q (err=%q, steps=%v)", final.Status, final.Error, final.Steps)
	}
	if atomic.LoadInt64(&remotePulls) != 1 {
		t.Errorf("remote pulls = %d, want 1 (only n2)", remotePulls)
	}
	fake.mu.Lock()
	localPulls := len(fake.pulled)
	fake.mu.Unlock()
	if localPulls != 1 {
		t.Errorf("local engine pulls = %d, want 1 (only self n1)", localPulls)
	}
	if final.Service != "web" {
		t.Errorf("op.Service = %q, want web", final.Service)
	}
}

func TestDistributeImageAllNodes(t *testing.T) {
	var remotePulls int64
	nodeSrv := nodePullServer(t, &remotePulls)
	defer nodeSrv.Close()
	remoteAddr := strings.TrimPrefix(nodeSrv.URL, "http://")

	fake := &fakeDistributeDocker{
		nodes: []docker.Node{
			newNode("n1", "manager-1", "ready", "10.0.0.1"),
			newNode("n2", "worker-1", "ready", remoteAddr),
			// down node: not in the addr map, excluded from all_nodes targets
			newNode("n4", "worker-3", "down", "10.0.0.4"),
		},
		selfID: "n1",
	}
	o := New(fake, NewOperationStore(100), nil)

	op, err := o.DistributeImage(context.Background(), "10.0.0.1:6060/app:2.0.0", "", true)
	if err != nil {
		t.Fatalf("DistributeImage: %v", err)
	}
	final := waitForTerminalOp(t, o, op.ID)
	if final.Status != OpStatusDone {
		t.Fatalf("status = %q (err=%q)", final.Status, final.Error)
	}
	if atomic.LoadInt64(&remotePulls) != 1 {
		t.Errorf("remote pulls = %d, want 1 (only n2)", remotePulls)
	}
	if final.Service != "10.0.0.1:6060/app:2.0.0" {
		t.Errorf("op.Service = %q, want the image label for all_nodes without service", final.Service)
	}
}

func TestDistributeImagePartialFailure(t *testing.T) {
	var remotePulls int64
	nodeSrv := nodePullServer(t, &remotePulls)
	defer nodeSrv.Close()
	remoteAddr := strings.TrimPrefix(nodeSrv.URL, "http://")

	// n4 is down but still holds a task (stale placement) — its pull must
	// surface as FAILED and the op must end partial, not silently skip it.
	fake := &fakeDistributeDocker{
		nodes: []docker.Node{
			newNode("n1", "manager-1", "ready", "10.0.0.1"),
			newNode("n2", "worker-1", "ready", remoteAddr),
			newNode("n4", "worker-3", "down", "10.0.0.4"),
		},
		selfID: "n1",
		svc:    docker.Service{ID: "svc1"},
		tasks: []docker.Task{
			{ID: "t1", NodeID: "n2", DesiredState: "running"},
			{ID: "t2", NodeID: "n4", DesiredState: "running"},
		},
	}
	o := New(fake, NewOperationStore(100), nil)

	op, err := o.DistributeImage(context.Background(), "app:1.0", "web", false)
	if err != nil {
		t.Fatalf("DistributeImage: %v", err)
	}
	final := waitForTerminalOp(t, o, op.ID)
	if final.Status != OpStatusPartial {
		t.Fatalf("status = %q, want partial", final.Status)
	}
	joined := strings.Join(final.Steps, "\n")
	if !strings.Contains(joined, "worker-3: FAILED") {
		t.Errorf("steps missing worker-3 failure line: %v", final.Steps)
	}
	if atomic.LoadInt64(&remotePulls) != 1 {
		t.Errorf("remote pulls = %d, want 1", remotePulls)
	}
}

func TestDistributeImageValidation(t *testing.T) {
	fake := &fakeDistributeDocker{selfID: "n1"}
	o := New(fake, NewOperationStore(100), nil)

	if _, err := o.DistributeImage(context.Background(), "", "web", false); err == nil {
		t.Error("empty image: want error")
	}
	if _, err := o.DistributeImage(context.Background(), "app:1", "", false); err == nil {
		t.Error("no service without all_nodes: want error")
	}
	// Service with no running tasks → explicit error, no operation.
	fake.svc = docker.Service{ID: "svc1"}
	if _, err := o.DistributeImage(context.Background(), "app:1", "web", false); err == nil {
		t.Error("service without tasks: want error")
	}
}

// TestDistributeImageNonManager 非-manager 节点直接拒绝（与编排写操作同语义）。
func TestDistributeImageNonManager(t *testing.T) {
	fake := &fakeDistributeDocker{selfID: "n1"}
	// override Info to report no control plane
	fake.nodes = nil
	o := New(nonManagerClient{fake}, NewOperationStore(100), nil)
	if _, err := o.DistributeImage(context.Background(), "app:1", "web", true); err == nil {
		t.Fatal("want error on non-manager daemon")
	}
}

type nonManagerClient struct{ docker.Client }

func (c nonManagerClient) Info(context.Context) (docker.Info, error) {
	return docker.Info{}, nil
}

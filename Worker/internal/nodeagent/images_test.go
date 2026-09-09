package nodeagent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// fakePullDocker records ImagePull calls (the only behavior pullImage needs).
type fakePullDocker struct {
	docker.Client // embedded: stubs panic if an unexpected method is called

	mu      sync.Mutex
	pulled  []string
	pullErr error
}

func (f *fakePullDocker) ImagePull(_ context.Context, ref, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pullErr != nil {
		return f.pullErr
	}
	f.pulled = append(f.pulled, ref)
	return nil
}

// TestPullImage 覆盖 POST /api/v1/local/images/pull：正常拉取回 ok、空 image
// 400、拉取失败回 502 + message。
func TestPullImage(t *testing.T) {
	f := &fakePullDocker{}
	a := New(f, nil, nil)

	srv := httptest.NewServer(http.HandlerFunc(a.pullImage))
	t.Cleanup(srv.Close)

	// ok path
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"image":"10.0.0.1:6060/app:1.2.8"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	f.mu.Lock()
	if len(f.pulled) != 1 || f.pulled[0] != "10.0.0.1:6060/app:1.2.8" {
		t.Errorf("pulled = %v, want one pull of the requested ref", f.pulled)
	}
	f.mu.Unlock()

	// empty image → 400
	resp2, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"image":""}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Errorf("empty image status = %d, want 400", resp2.StatusCode)
	}

	// engine failure → 502 with message
	f.pullErr = context.DeadlineExceeded
	resp3, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"image":"app:1"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadGateway {
		t.Errorf("engine failure status = %d, want 502", resp3.StatusCode)
	}
}

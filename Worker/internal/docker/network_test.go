package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestInspectNetwork 验证 GET /networks/{id} 的请求形态、解码与非 2xx 错误映射
// （反解网络 ID 的兜底查询）。
func TestInspectNetwork(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_, _ = w.Write([]byte(`{"Name":"host","Id":"0f2d1c3b4a5968778695a4b3c2d1e0faabbccddeeff00112233445566778899","Scope":"local"}`))
	}))
	defer srv.Close()

	cli, err := NewWithHost(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	const id = "0f2d1c3b4a5968778695a4b3c2d1e0faabbccddeeff00112233445566778899"
	nw, err := cli.InspectNetwork(context.Background(), id)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/networks/"+id {
		t.Fatalf("want GET /networks/<id>, got %s %s", gotMethod, gotPath)
	}
	if nw.ID != id || nw.Name != "host" || nw.Scope != "local" {
		t.Fatalf("decoded network = %+v", nw)
	}

	// 404 → 错误（调用方按 best-effort 保留原始 ID）
	srvErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"network gone not found"}`))
	}))
	defer srvErr.Close()
	cliErr, err := NewWithHost(srvErr.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cliErr.InspectNetwork(context.Background(), "gone"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("want 404 error with docker message, got %v", err)
	}
}

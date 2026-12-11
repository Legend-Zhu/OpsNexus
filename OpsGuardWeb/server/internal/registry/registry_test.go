package registry

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

func tempStore(t *testing.T) *Store {
	t.Helper()
	st, err := NewStore(filepath.Join(t.TempDir(), "registry"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	return st
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ---- 存储层 ----

func TestBlobUploadRoundtrip(t *testing.T) {
	st := tempStore(t)
	content := []byte("fake layer content")
	digest := sha256Digest(content)

	uuid := st.StartUpload()
	if _, err := st.AppendUpload(uuid, bytes.NewReader(content[:5])); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendUpload(uuid, bytes.NewReader(content[5:])); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishUpload(uuid, digest, nil); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if !st.HasBlob(digest) {
		t.Fatal("blob should exist")
	}
	r, size, err := st.OpenBlob(digest)
	if err != nil || size != int64(len(content)) {
		t.Fatalf("open: %v size=%d", err, size)
	}
	r.Close()

	// digest 不匹配 → 拒绝
	uuid2 := st.StartUpload()
	_, _ = st.AppendUpload(uuid2, bytes.NewReader(content))
	bad := "sha256:" + strings.Repeat("0", 64)
	if err := st.FinishUpload(uuid2, bad, nil); err == nil {
		t.Fatal("digest mismatch should fail")
	}
}

func TestManifestLifecycle(t *testing.T) {
	st := tempStore(t)
	cfgBlob := []byte(`{"architecture":"amd64"}`)
	cfgDigest := sha256Digest(cfgBlob)
	layerBlob := []byte("layer-tar-bytes")
	layerDigest := sha256Digest(layerBlob)
	for d, c := range map[string][]byte{cfgDigest: cfgBlob, layerDigest: layerBlob} {
		if err := st.putBlob(d, c); err != nil {
			t.Fatal(err)
		}
	}
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json",
		"config":{"digest":"%s"},"layers":[{"digest":"%s"}]}`, cfgDigest, layerDigest)
	mt := "application/vnd.docker.distribution.manifest.v2+json"

	digest, err := st.PutManifest("ops/myapp", "v1", mt, []byte(manifest))
	if err != nil {
		t.Fatalf("put manifest: %v", err)
	}
	// 按 tag / digest 读
	if _, data, err := st.GetManifest("ops/myapp", "v1"); err != nil || !bytes.Equal(data, []byte(manifest)) {
		t.Fatalf("get by tag: %v", err)
	}
	if ct, _, err := st.GetManifest("ops/myapp", digest); err != nil || ct != mt {
		t.Fatalf("get by digest: %v ct=%q", err, ct)
	}
	// 引用缺失的 blob → 拒绝
	badManifest := fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":"%s"},"layers":[{"digest":"sha256:%s"}]}`,
		cfgDigest, strings.Repeat("f", 64))
	if _, err := st.PutManifest("ops/myapp", "v2", mt, []byte(badManifest)); err == nil {
		t.Fatal("manifest with missing blob should fail")
	}
	// catalog / tags / size
	if cats := st.Catalog(); len(cats) != 1 || cats[0] != "ops/myapp" {
		t.Fatalf("catalog: %v", cats)
	}
	tags, _ := st.Tags("ops/myapp")
	if len(tags) != 1 || tags[0].Tag != "v1" || tags[0].Size != int64(len(cfgBlob)+len(layerBlob)) {
		t.Fatalf("tags: %+v", tags)
	}
	// 删除 manifest → sweep 后 blob 清理
	if err := st.DeleteManifest("ops/myapp", digest); err != nil {
		t.Fatal(err)
	}
	if tags, _ := st.Tags("ops/myapp"); len(tags) != 0 {
		t.Fatalf("tags after delete: %v", tags)
	}
	if n := st.SweepBlobs(); n != 2 {
		t.Fatalf("swept %d blobs, want 2", n)
	}
	if st.HasBlob(cfgDigest) || st.HasBlob(layerDigest) {
		t.Fatal("orphan blobs should be swept")
	}
}

func TestDeleteRepo(t *testing.T) {
	st := tempStore(t)
	cfgDigest := sha256Digest([]byte("{}"))
	_ = st.putBlob(cfgDigest, []byte("{}"))
	mt := "application/vnd.docker.distribution.manifest.v2+json"
	put := func(name, tag string, layer []byte) {
		ld := sha256Digest(layer)
		_ = st.putBlob(ld, layer)
		m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"digest":"%s"},"layers":[{"digest":"%s"}]}`, mt, cfgDigest, ld)
		if _, err := st.PutManifest(name, tag, mt, []byte(m)); err != nil {
			t.Fatalf("put %s:%s: %v", name, tag, err)
		}
	}
	put("ops/myapp", "v1", []byte("layer-a"))
	put("other", "v1", []byte("layer-b"))

	if !st.DeleteRepo("ops/myapp") {
		t.Fatal("delete repo should succeed")
	}
	if st.DeleteRepo("ops/myapp") {
		t.Fatal("re-delete should report not found")
	}
	if st.DeleteRepo("../evil") {
		t.Fatal("invalid name should be rejected")
	}
	if _, err := st.Tags("ops/myapp"); err != ErrNameUnknown {
		t.Fatalf("tags after delete: %v", err)
	}
	if cats := st.Catalog(); len(cats) != 1 || cats[0] != "other" {
		t.Fatalf("catalog: %v", cats)
	}
	// ops/myapp 独占的 layer-a 被清理;共享 config 与 other 的 layer-b 保留
	if n := st.SweepBlobs(); n != 1 {
		t.Fatalf("swept %d blobs, want 1", n)
	}
	if st.HasBlob(sha256Digest([]byte("layer-a"))) {
		t.Fatal("orphan layer should be swept")
	}
	if !st.HasBlob(cfgDigest) || !st.HasBlob(sha256Digest([]byte("layer-b"))) {
		t.Fatal("blobs still referenced by other repo should remain")
	}
}

// ---- GC 与并发 push ----

// TestSweepBlobsQuietSkipsActivePush 回归:docker push 是「先传 blob,最后 PUT
// manifest」,在此期间 blob 在引用图上无引用。如果此刻跑 mark-sweep,会把刚
// 上传的 config/layer 删掉,manifest 校验随即 BLOB_UNKNOWN(docker 报
// "blob unknown" 并重试)。quiet 版必须跳过。
func TestSweepBlobsQuietSkipsActivePush(t *testing.T) {
	st := tempStore(t)
	content := []byte("layer-just-pushed")
	d := sha256Digest(content)
	if err := st.putBlob(d, content); err != nil {
		t.Fatal(err)
	}
	if n := st.SweepBlobsQuiet(GCGrace); n != 0 {
		t.Fatalf("quiet sweep removed %d blobs while push was in flight", n)
	}
	if !st.HasBlob(d) {
		t.Fatal("blob pushed but not yet referenced by a manifest must survive GC")
	}
	// manifest 落盘后,GC 才有引用可依
	mt := "application/vnd.docker.distribution.manifest.v2+json"
	m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"digest":"%s"},"layers":[]}`, mt, d)
	if _, err := st.PutManifest("app", "v1", mt, []byte(m)); err != nil {
		t.Fatalf("manifest put after quiet sweep: %v", err)
	}
}

// TestSweepBlobsQuietRunsWhenIdle 安静期过后(且对象已超过宽限期)正常回收。
func TestSweepBlobsQuietRunsWhenIdle(t *testing.T) {
	st := tempStore(t)
	content := []byte("orphan layer")
	d := sha256Digest(content)
	if err := st.putBlob(d, content); err != nil {
		t.Fatal(err)
	}
	grace := 20 * time.Millisecond
	time.Sleep(40 * time.Millisecond) // 越过安静期 + mtime 宽限
	if n := st.SweepBlobsQuiet(grace); n != 1 {
		t.Fatalf("idle sweep removed %d blobs, want 1", n)
	}
	if st.HasBlob(d) {
		t.Fatal("orphan blob should be swept once the repo is idle")
	}
}

// TestApplyRetentionTrimsTagsButKeepsInFlightBlob 保留策略的 tag 裁剪立即生效，
// 但无引用 blob 的回收必须等安静期：否则会删掉并发 build 已上传、manifest
// 尚未落盘的 config/layer blob（线上 8+ 次 "blob unknown" 重试的根因）。
func TestApplyRetentionTrimsTagsButKeepsInFlightBlob(t *testing.T) {
	st := tempStore(t)
	cfgDigest := sha256Digest([]byte("{}"))
	_ = st.putBlob(cfgDigest, []byte("{}"))
	mt := "application/vnd.docker.distribution.manifest.v2+json"
	for i := 0; i < 3; i++ {
		m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"digest":"%s"},"layers":[]}`, mt, cfgDigest)
		if _, err := st.PutManifest("app", fmt.Sprintf("v%d", i), mt, []byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	trimmed, swept := st.ApplyRetention(1)
	if trimmed != 2 {
		t.Fatalf("trimmed=%d, want 2 (tag 裁剪应立即生效)", trimmed)
	}
	if swept != 0 {
		t.Fatalf("swept=%d, want 0 (推送活动期内不得回收 blob)", swept)
	}
	if tags, _ := st.Tags("app"); len(tags) != 1 || tags[0].Tag != "v2" {
		t.Fatalf("remaining tags: %+v", tags)
	}
	if !st.HasBlob(cfgDigest) {
		t.Fatal("blob referenced by the surviving tag must remain")
	}
}

// TestConcurrentPushDroppedByForcedSweep 复现线上故障（今天 8+ 次构建重试）：
// build B 的 config blob 已上传但 manifest 还没 PUT，此时 build A 完成并触发
// 强制 mark-sweep，B 的 blob 被当作无引用删除，B 随后 PUT manifest 就得到
// BLOB_UNKNOWN（docker push 输出 "blob unknown"）。生产路径已改为
// SweepBlobsQuiet/ApplyRetention（推送路径不再强制回收），此测试固化根因，
// 防止再把强制版加回推送路径。
func TestConcurrentPushDroppedByForcedSweep(t *testing.T) {
	st := tempStore(t)
	mt := "application/vnd.docker.distribution.manifest.v2+json"

	// build B:config blob 先落盘(manifest 尚未推)
	cfgB := []byte(`{"os":"linux","architecture":"amd64"}`)
	cdB := sha256Digest(cfgB)
	if err := st.putBlob(cdB, cfgB); err != nil {
		t.Fatal(err)
	}

	// build A:blob + manifest 完成,随后执行旧行为(强制 sweep)
	cfgA := []byte(`{"os":"linux","architecture":"arm64"}`)
	cdA := sha256Digest(cfgA)
	layerA := []byte("layer-a")
	ldA := sha256Digest(layerA)
	for d, c := range map[string][]byte{cdA: cfgA, ldA: layerA} {
		if err := st.putBlob(d, c); err != nil {
			t.Fatal(err)
		}
	}
	mA := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"digest":"%s"},"layers":[{"digest":"%s"}]}`, mt, cdA, ldA)
	if _, err := st.PutManifest("a", "v1", mt, []byte(mA)); err != nil {
		t.Fatal(err)
	}
	st.SweepBlobs() // 旧的同步 GC 行为

	// B 的 manifest 现在引用了一个已被删掉的 blob
	mB := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"digest":"%s"},"layers":[]}`, mt, cdB)
	if _, err := st.PutManifest("b", "v1", mt, []byte(mB)); !errors.Is(err, ErrBlobUnknown) {
		t.Fatalf("expected BLOB_UNKNOWN for in-flight blob, got %v", err)
	}
}

// TestHTTPConcurrentPushWithRetentionGC 端到端：两个仓库并发走完整的 OCI push
// 序列（blob → manifest），每次 PUT manifest 都会触发保留策略。旧实现在这里
// 同步 mark-sweep，会把另一个仓库刚上传的 blob 删掉（manifest 404 BLOB_UNKNOWN）。
func TestHTTPConcurrentPushWithRetentionGC(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, err := NewService(Config{Storage: filepath.Join(t.TempDir(), "reg"), RetentionPerRepo: 2}, "8090")
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Any("/v2/*rest", svc.V2)
	do := func(method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	mt := "application/vnd.docker.distribution.manifest.v2+json"
	errCh := make(chan error, 32)
	var wg sync.WaitGroup
	for n := 0; n < 2; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			repo := fmt.Sprintf("web%d", n)
			for j := 0; j < 5; j++ {
				cfg := []byte(fmt.Sprintf(`{"repo":%d,"seq":%d}`, n, j))
				cd := sha256Digest(cfg)
				layer := []byte(fmt.Sprintf("layer-%d-%d", n, j))
				ld := sha256Digest(layer)
				for _, bl := range []struct {
					digest string
					data   []byte
				}{{cd, cfg}, {ld, layer}} {
					if w := do("POST", "/v2/"+repo+"/blobs/uploads/?digest="+bl.digest, bl.data, nil); w.Code != 201 {
						errCh <- fmt.Errorf("%s blob %s: %d %s", repo, bl.digest, w.Code, w.Body.String())
						return
					}
				}
				m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"digest":"%s"},"layers":[{"digest":"%s"}]}`, mt, cd, ld)
				if w := do("PUT", "/v2/"+repo+"/manifests/v"+fmt.Sprint(j), []byte(m), map[string]string{"Content-Type": mt}); w.Code != 201 {
					errCh <- fmt.Errorf("%s manifest v%d: %d %s", repo, j, w.Code, w.Body.String())
					return
				}
			}
		}(n)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent push failed: %v", err)
	}
}

// TestConcurrentPushesWithBackgroundGC 模拟多 build 并发推送 + 后台 GC：
// 修复前 mark-sweep 会在 push 中途把未挂 manifest 的 blob 删掉（docker push
// 报 "blob unknown" 并重试），现在推送路径只做「安静期外」的回收，所有
// manifest 都应 PUT 成功。
func TestConcurrentPushesWithBackgroundGC(t *testing.T) {
	st := tempStore(t)
	mt := "application/vnd.docker.distribution.manifest.v2+json"

	stopGC := make(chan struct{})
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for {
			select {
			case <-stopGC:
				return
			case <-time.After(2 * time.Millisecond):
				st.ApplyRetention(1)
			}
		}
	}()

	errCh := make(chan error, 64)
	var buildWG sync.WaitGroup
	for n := 0; n < 4; n++ {
		buildWG.Add(1)
		go func(n int) {
			defer buildWG.Done()
			cfg := []byte(fmt.Sprintf(`{"build":%d}`, n))
			cd := sha256Digest(cfg)
			for j := 0; j < 20; j++ {
				layer := []byte(fmt.Sprintf("layer-%d-%d", n, j))
				ld := sha256Digest(layer)
				for d, c := range map[string][]byte{cd: cfg, ld: layer} {
					if err := st.putBlob(d, c); err != nil {
						errCh <- err
						return
					}
				}
				m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"digest":"%s"},"layers":[{"digest":"%s"}]}`, mt, cd, ld)
				if _, err := st.PutManifest(fmt.Sprintf("app%d", n), fmt.Sprintf("v%d", j), mt, []byte(m)); err != nil {
					errCh <- fmt.Errorf("build %d v%d: %w", n, j, err)
					return
				}
			}
		}(n)
	}
	buildWG.Wait()
	close(stopGC)
	gcWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent push failed: %v", err)
	}
}

func TestRetention(t *testing.T) {
	st := tempStore(t)
	cfgDigest := sha256Digest([]byte("{}"))
	_ = st.putBlob(cfgDigest, []byte("{}"))
	mt := "application/vnd.docker.distribution.manifest.v2+json"
	// 5 个 tag,各自独立 layer blob
	for i := 0; i < 5; i++ {
		layer := []byte(fmt.Sprintf("layer-%d", i))
		ld := sha256Digest(layer)
		_ = st.putBlob(ld, layer)
		m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"digest":"%s"},"layers":[{"digest":"%s"}]}`, mt, cfgDigest, ld)
		if _, err := st.PutManifest("app", fmt.Sprintf("v%d", i), mt, []byte(m)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // 保证 tag 时间有序
	}
	trimmed, swept := st.ApplyRetention(2)
	if trimmed != 3 {
		t.Fatalf("trimmed=%d, want 3", trimmed)
	}
	if swept != 0 {
		t.Fatalf("swept=%d, want 0 (刚刚有推送,不得回收 blob)", swept)
	}
	tags, _ := st.Tags("app")
	if len(tags) != 2 || tags[0].Tag != "v4" || tags[1].Tag != "v3" {
		t.Fatalf("remaining tags: %+v", tags)
	}
	// 被裁剪 tag 的 layer blob 此时仍在盘上,等安静期后由 GC 回收
	if !st.HasBlob(sha256Digest([]byte("layer-0"))) {
		t.Fatal("blob must survive until the repo goes quiet")
	}
	if n := st.SweepBlobs(); n != 3 {
		t.Fatalf("forced sweep removed %d blobs, want 3", n)
	}
	for i := 0; i < 3; i++ {
		if st.HasBlob(sha256Digest([]byte(fmt.Sprintf("layer-%d", i)))) {
			t.Fatalf("orphan layer-%d should be swept", i)
		}
	}
	if !st.HasBlob(cfgDigest) {
		t.Fatal("shared config blob should remain")
	}
}

// ---- HTTP 全流程(模拟 docker client) ----

func TestV2HTTPFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, err := NewService(Config{Storage: filepath.Join(t.TempDir(), "reg")}, "8090")
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Any("/v2/*rest", svc.V2)

	do := func(method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 探活
	if w := do("GET", "/v2/", nil, nil); w.Code != 200 {
		t.Fatalf("ping: %d", w.Code)
	}
	// 推 blob(分片:POST → PATCH → PUT digest)
	layer := []byte("some layer bytes")
	ld := sha256Digest(layer)
	w := do("POST", "/v2/myapp/blobs/uploads/", nil, nil)
	if w.Code != 202 {
		t.Fatalf("start upload: %d %s", w.Code, w.Body.String())
	}
	loc := w.Header().Get("Location")
	w = do("PATCH", loc, layer, nil)
	if w.Code != 202 {
		t.Fatalf("patch: %d", w.Code)
	}
	w = do("PUT", loc+"?digest="+ld, nil, nil)
	if w.Code != 201 {
		t.Fatalf("finish: %d %s", w.Code, w.Body.String())
	}
	// config blob(monolithic POST)
	cfg := []byte(`{"architecture":"amd64","os":"linux"}`)
	cd := sha256Digest(cfg)
	if w := do("POST", "/v2/myapp/blobs/uploads/?digest="+cd, cfg, nil); w.Code != 201 {
		t.Fatalf("monolithic: %d %s", w.Code, w.Body.String())
	}
	// 推 manifest
	mt := "application/vnd.docker.distribution.manifest.v2+json"
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%s","config":{"digest":"%s"},"layers":[{"digest":"%s"}]}`, mt, cd, ld)
	w = do("PUT", "/v2/myapp/manifests/v1.0", []byte(manifest), map[string]string{"Content-Type": mt})
	if w.Code != 201 {
		t.Fatalf("put manifest: %d %s", w.Code, w.Body.String())
	}
	// 拉 manifest(tag + digest)
	w = do("GET", "/v2/myapp/manifests/v1.0", nil, nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != mt || w.Body.String() != manifest {
		t.Fatalf("get manifest: %d %v", w.Code, w.Header())
	}
	md := w.Header().Get("Docker-Content-Digest")
	if w := do("GET", "/v2/myapp/manifests/"+md, nil, nil); w.Code != 200 {
		t.Fatalf("get by digest: %d", w.Code)
	}
	// 拉 blob / HEAD blob
	if w := do("GET", "/v2/myapp/blobs/"+ld, nil, nil); w.Code != 200 || w.Body.String() != string(layer) {
		t.Fatalf("get blob: %d", w.Code)
	}
	if w := do("HEAD", "/v2/myapp/blobs/"+ld, nil, nil); w.Code != 200 {
		t.Fatalf("head blob: %d", w.Code)
	}
	// catalog / tags
	w = do("GET", "/v2/_catalog", nil, nil)
	if !strings.Contains(w.Body.String(), "myapp") {
		t.Fatalf("catalog: %s", w.Body.String())
	}
	w = do("GET", "/v2/myapp/tags/list", nil, nil)
	if !strings.Contains(w.Body.String(), "v1.0") {
		t.Fatalf("tags: %s", w.Body.String())
	}
	// 删除 manifest → 再拉 404
	if w := do("DELETE", "/v2/myapp/manifests/"+md, nil, nil); w.Code != 202 {
		t.Fatalf("delete: %d", w.Code)
	}
	if w := do("GET", "/v2/myapp/manifests/v1.0", nil, nil); w.Code != 404 {
		t.Fatalf("get after delete: %d", w.Code)
	}
}

// ---- basic auth ----

func TestBasicAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hash, _ := bcryptHash("s3cret")
	users := map[string]string{"ops": hash, "dev": "{PLAIN}pass123"}

	mw := basicAuth(users)
	check := func(authHeader string) int {
		r := gin.New()
		r.Use(mw)
		r.GET("/v2/", func(c *gin.Context) { c.Status(200) })
		req := httptest.NewRequest("GET", "/v2/", nil)
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if check("") != 401 {
		t.Fatal("no auth should 401")
	}
	if check(basicHdr("ops", "s3cret")) != 200 {
		t.Fatal("bcrypt user should pass")
	}
	if check(basicHdr("dev", "pass123")) != 200 {
		t.Fatal("plain user should pass")
	}
	if check(basicHdr("ops", "wrong")) != 401 {
		t.Fatal("wrong password should 401")
	}
	if check(basicHdr("nobody", "x")) != 401 {
		t.Fatal("unknown user should 401")
	}
	// 无 users → 放行
	open := basicAuth(nil)
	r := gin.New()
	r.Use(open)
	r.GET("/v2/", func(c *gin.Context) { c.Status(200) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/v2/", nil))
	if w.Code != 200 {
		t.Fatal("empty users should allow")
	}
}

func basicHdr(u, p string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u+":"+p))
}

func bcryptHash(p string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	return string(h), err
}

// ---- zip 解压 ----

func TestExtractZip(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "ctx.zip")
	f, _ := os.Create(zipPath)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("app/Dockerfile")
	w.Write([]byte("FROM scratch"))
	w, _ = zw.Create("app/docker-entrypoint.sh")
	w.Write([]byte("#!/bin/sh"))
	w, _ = zw.Create("../evil") // zip-slip 条目
	zw.Close()
	f.Close()

	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	if _, err := extractZip(zipPath, filepath.Join(dir, "out"), "Dockerfile", logf); err == nil ||
		!strings.Contains(err.Error(), "非法路径") {
		t.Fatalf("zip-slip should be rejected: %v", err)
	}

	// 正常包:Dockerfile 在子目录 → context 取其目录
	zipPath2 := filepath.Join(dir, "ok.zip")
	f, _ = os.Create(zipPath2)
	zw = zip.NewWriter(f)
	w, _ = zw.Create("app/Dockerfile")
	w.Write([]byte("FROM scratch"))
	w, _ = zw.Create("app/run.sh")
	w.Write([]byte("#!/bin/sh"))
	zw.Close()
	f.Close()
	out := filepath.Join(dir, "out2")
	buildDir, err := extractZip(zipPath2, out, "Dockerfile", logf)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if filepath.Base(buildDir) != "app" {
		t.Fatalf("buildDir=%s, want .../app", buildDir)
	}
	if runtime.GOOS != "windows" {
		// Windows 无 Unix 可执行位,跳过断言(部署目标为 Linux)
		fi, err := os.Stat(filepath.Join(buildDir, "run.sh"))
		if err != nil || fi.Mode().Perm()&0o100 == 0 {
			t.Fatal(".sh should be executable")
		}
	}

	// 缺 Dockerfile → 报错
	zipPath3 := filepath.Join(dir, "bad.zip")
	f, _ = os.Create(zipPath3)
	zw = zip.NewWriter(f)
	w, _ = zw.Create("readme.txt")
	w.Write([]byte("x"))
	zw.Close()
	f.Close()
	if _, err := extractZip(zipPath3, filepath.Join(dir, "out3"), "Dockerfile", logf); err == nil {
		t.Fatal("missing Dockerfile should fail")
	}
}

// ---- 构建状态机(fake runner) ----

type fakeRunner struct{ failAt string }

func (f fakeRunner) LookPath(string) bool { return true }
func (f fakeRunner) Run(_ context.Context, _ string, logf func(string, ...any), name string, args ...string) error {
	logf("$ %s %v", name, args)
	if f.failAt != "" && len(args) > 0 && args[0] == f.failAt {
		return fmt.Errorf("exit 1")
	}
	return nil
}

func TestBuildFlowSuccess(t *testing.T) {
	svc, err := NewService(Config{Storage: filepath.Join(t.TempDir(), "reg"), Hostname: "registry.opsguard"}, "8090")
	if err != nil {
		t.Fatal(err)
	}
	svc.testRunner = fakeRunner{}

	zipPath := makeCtxZip(t)
	task, err := svc.SubmitBuild(zipPath, "ops/myapp", "v1", "")
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	final := waitTask(t, svc, task.ID)
	if final.Status != BsSuccess {
		t.Fatalf("status=%s err=%s logs=%v", final.Status, final.Error, final.Logs)
	}
	if final.Image != "127.0.0.1:8090/ops/myapp:v1" {
		t.Fatalf("image=%s", final.Image)
	}
	// 名称校验
	if _, err := svc.SubmitBuild(makeCtxZip(t), "bad;name", "v1", ""); err == nil {
		t.Fatal("bad name should be rejected")
	}
}

func TestBuildFlowFailure(t *testing.T) {
	svc, _ := NewService(Config{Storage: filepath.Join(t.TempDir(), "reg")}, "8090")
	svc.testRunner = fakeRunner{failAt: "build"}
	task, _ := svc.SubmitBuild(makeCtxZip(t), "app", "v1", "")
	final := waitTask(t, svc, task.ID)
	if final.Status != BsFailed || final.Error == "" {
		t.Fatalf("status=%s err=%s", final.Status, final.Error)
	}
}

func makeCtxZip(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ctx.zip")
	f, _ := os.Create(p)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("Dockerfile")
	w.Write([]byte("FROM scratch"))
	zw.Close()
	f.Close()
	return p
}

func waitTask(t *testing.T, svc *Service, id string) *BuildTask {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		task := svc.GetBuild(id)
		if task != nil && (task.Status == BsSuccess || task.Status == BsFailed) {
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("task did not finish in time")
	return nil
}

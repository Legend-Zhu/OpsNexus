package orchestrator

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// Engine network IDs are 64 hex chars.
const (
	overlayNetID = "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f809"
	hostNetID    = "0f2d1c3b4a5968778695a4b3c2d1e0faabbccddeeff00112233445566778899"
)

// fakeNetworkDocker answers the two network lookups reverse translation uses:
// the network list (GET /networks) and the per-ID inspect (GET /networks/<id>).
type fakeNetworkDocker struct {
	docker.Client
	live      docker.Service
	networks  []docker.Network          // network list
	listErr   error                     // network list failure injection
	byID      map[string]docker.Network // inspect answers; absent → 404
	inspected []string                  // inspect calls, in order
}

func (f *fakeNetworkDocker) ListNetworks(context.Context) ([]docker.Network, error) {
	return f.networks, f.listErr
}

func (f *fakeNetworkDocker) InspectNetwork(_ context.Context, id string) (docker.Network, error) {
	f.inspected = append(f.inspected, id)
	if nw, ok := f.byID[id]; ok {
		return nw, nil
	}
	return docker.Network{}, fmt.Errorf("docker api error 404: network %s not found", id)
}

func (f *fakeNetworkDocker) GetService(context.Context, string) (docker.Service, error) {
	return f.live, nil
}

// hostNetworkService 是宿主机网络服务的线上 spec：引擎建服务时把网络名解析
// 成 ID 落库，附件目标是 host 网络的 ID 而不是 "host"。
func hostNetworkService() docker.Service {
	return docker.Service{ID: "svc1", Spec: docker.ServiceSpec{
		Name: "worker",
		TaskTemplate: docker.TaskSpec{
			ContainerSpec: docker.ContainerSpec{Image: "app:1"},
			Networks:      []docker.NetworkAttachmentConfig{{Target: hostNetID}},
		},
	}}
}

// TestReverseTranslateResolvedInspectsUnlistedNetwork 网络列表查不到的附件目标
// （宿主机网络服务的 host 网络）回退 inspect 解析成名字；列表里有的不走 inspect。
func TestReverseTranslateResolvedInspectsUnlistedNetwork(t *testing.T) {
	f := &fakeNetworkDocker{
		networks: []docker.Network{{ID: overlayNetID, Name: "opsguard_default"}},
		byID:     map[string]docker.Network{hostNetID: {ID: hostNetID, Name: "host"}},
	}
	live := hostNetworkService()
	live.Spec.TaskTemplate.Networks = append(live.Spec.TaskTemplate.Networks, docker.NetworkAttachmentConfig{Target: overlayNetID})

	cfg, err := ReverseTranslateResolved(context.Background(), f, live)
	if err != nil {
		t.Fatalf("reverse translate: %v", err)
	}
	want := []config.NetworkAttachment{{Network: "host"}, {Network: "opsguard_default"}}
	if !reflect.DeepEqual(cfg.Service.Networks, want) {
		t.Fatalf("networks = %+v, want %+v", cfg.Service.Networks, want)
	}
	if want := []string{hostNetID}; !reflect.DeepEqual(f.inspected, want) {
		t.Fatalf("inspect calls = %v, want %v (listed networks must not be inspected)", f.inspected, want)
	}
}

// TestReverseTranslateResolvedListFailureInspectsOnceEach 网络列表失败时，每个
// 不同的未解析目标只 inspect 一次。
func TestReverseTranslateResolvedListFailureInspectsOnceEach(t *testing.T) {
	f := &fakeNetworkDocker{
		listErr: fmt.Errorf("daemon down"),
		byID:    map[string]docker.Network{overlayNetID: {ID: overlayNetID, Name: "opsguard_default"}},
	}
	live := hostNetworkService()
	live.Spec.TaskTemplate.Networks = append(live.Spec.TaskTemplate.Networks,
		docker.NetworkAttachmentConfig{Target: overlayNetID, Aliases: []string{"worker"}},
		docker.NetworkAttachmentConfig{Target: overlayNetID},
	)

	cfg, err := ReverseTranslateResolved(context.Background(), f, live)
	if err != nil {
		t.Fatalf("reverse translate: %v", err)
	}
	want := []config.NetworkAttachment{
		{Network: hostNetID}, // inspect 也查不到 → 保留原始 ID
		{Network: "opsguard_default", Aliases: []string{"worker"}},
		{Network: "opsguard_default"},
	}
	if !reflect.DeepEqual(cfg.Service.Networks, want) {
		t.Fatalf("networks = %+v, want %+v", cfg.Service.Networks, want)
	}
	if want := []string{hostNetID, overlayNetID}; !reflect.DeepEqual(f.inspected, want) {
		t.Fatalf("inspect calls = %v, want %v", f.inspected, want)
	}
}

// TestDiffConfigHostNetworkNoDrift 宿主机网络服务的配置快照写的是 `network: host`，
// 线上 spec 带的是 ID：反解必须解析成同一个名字，否则 service_diff 恒报 1 处差异。
func TestDiffConfigHostNetworkNoDrift(t *testing.T) {
	f := &fakeNetworkDocker{
		live: hostNetworkService(),
		byID: map[string]docker.Network{hostNetID: {ID: hostNetID, Name: "host"}},
	}
	o := New(f, NewOperationStore(10), nil)

	res, err := o.DiffConfig(context.Background(), "worker", []byte(
		"service:\n  name: worker\n  image: app:1\n  networks:\n    - host\n"))
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	if res.Drifted {
		t.Fatalf("phantom drift on a host-network service: %+v", res.Entries)
	}
}

// fakeHostNetUpdateDocker 让 Update 的 no-op 守卫也能解析 host 网络的 ID。
type fakeHostNetUpdateDocker struct {
	*fakeUpdateDocker
	nets *fakeNetworkDocker
}

func (f *fakeHostNetUpdateDocker) InspectNetwork(ctx context.Context, id string) (docker.Network, error) {
	return f.nets.InspectNetwork(ctx, id)
}

// TestUpdateNoOpHostNetworkService 宿主机网络服务「保存不改内容」：预填已是
// `network: host`，提交后与线上等价，必须命中 no-op，不触碰服务。
func TestUpdateNoOpHostNetworkService(t *testing.T) {
	cfgBase := &config.Config{Service: config.Service{Name: "worker", Image: "app:1", Networks: []config.NetworkAttachment{{Network: "host"}}}}
	cfgBase.ApplyDefaults()
	fake := &fakeHostNetUpdateDocker{
		fakeUpdateDocker: &fakeUpdateDocker{live: hostNetworkService(), selfID: "n1"},
		nets:             &fakeNetworkDocker{byID: map[string]docker.Network{hostNetID: {ID: hostNetID, Name: "host"}}},
	}
	o := New(fake, NewOperationStore(10), nil)

	op, err := o.Update(context.Background(), "worker", cfgBase)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if op.Status != OpStatusDone {
		t.Fatalf("status = %q, want done (no-op): steps %v", op.Status, op.Steps)
	}
	if evts := fake.snapshotEvents(); len(evts) != 0 {
		t.Errorf("service touched on a no-op save: %v", evts)
	}
}

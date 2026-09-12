package grpcapi

import (
	"context"
	"testing"

	"google.golang.org/grpc/metadata"
)

// TestUnspecifiedHost portal 集群实测：swarm init 未钉 advertise-addr 时，
// 节点 Status.Addr 为 0.0.0.0。这种地址拨号会落在 loopback（即本实例），
// leader 转发必须把它识别为不可用。
func TestUnspecifiedHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"0.0.0.0", true},
		{"::", true},
		{"", true},
		{"::ffff:0.0.0.0", true}, // ParseIP 归一为未指定地址
		{"10.60.171.176", false},
		{"NXYJGLT-ZHYY-b-3", false}, // 主机名（即便解析不了也不是"未指定"）
		{"127.0.0.1", false},        // loopback 不属于未指定——转发到它合法
	}
	for _, tc := range cases {
		if got := unspecifiedHost(tc.host); got != tc.want {
			t.Errorf("unspecifiedHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

// TestForwardedFromLeader 转发标记的读写对称：forwardCtx 打标后，
// forwardedFromLeader 必须能识别，保证被转发的写 RPC 不再二次转发。
func TestForwardedFromLeader(t *testing.T) {
	if forwardedFromLeader(context.Background()) {
		t.Fatal("plain ctx must not be marked forwarded")
	}
	md := metadata.Pairs(forwardedMetaKey, "1")
	if !forwardedFromLeader(metadata.NewIncomingContext(context.Background(), md)) {
		t.Fatal("ctx with forward marker must be detected")
	}
}

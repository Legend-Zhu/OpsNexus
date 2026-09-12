package config

import (
	"strings"
	"testing"
)

// TestValidateHostsBothForms hosts 契约接受两种形态：docker CLI --host-add 的
// 输入形式 "hostname:IP"，以及引擎落库/线上 spec 反解出来的 "IP hostname"
// /etc/hosts 行形式（portal third-auth 实测：--host-add 冒号输入落库为空格形式，
// 收编必须原样过校验）。其他形态拒绝。
func TestValidateHostsBothForms(t *testing.T) {
	cases := []struct {
		entry string
		ok    bool
	}{
		{"openplatform.nxnzt.cn:172.31.121.45", true},  // 冒号形式
		{"172.31.121.45 openplatform.nxnzt.cn", true},  // 引擎形式
		{"10.60.187.26 xc-web.nxnzt.cn", true},         // 引擎形式
		{"openplatform.nxnzt.cn=172.31.121.45", false}, // 键值形式不支持
		{"172.31.121.45", false},                       // 缺主机名
		{"openplatform.nxnzt.cn 172.31.121.45", false}, // 空格形式必须 IP 在前
		{"nodomain:nodomain", false},                   // 冒号形式第二段必须是 IP
	}
	for _, tc := range cases {
		yml := `
service:
  name: web
  image: nginx:1
  hosts: ["` + tc.entry + `"]
`
		_, err := LoadBytes("deploy.yaml", []byte(yml))
		if tc.ok && err != nil {
			t.Errorf("entry %q: expected valid, got %v", tc.entry, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "hosts[0]")) {
			t.Errorf("entry %q: expected hosts[0] format error, got: %v", tc.entry, err)
		}
	}
}

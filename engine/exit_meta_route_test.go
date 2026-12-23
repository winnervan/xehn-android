package engine

import "testing"

func TestExitMetaProxyPort(t *testing.T) {
	cases := []struct {
		name         string
		egress       string
		hostInTunnel bool
		mixedPort    int
		wantPort     int
		wantOK       bool
	}{
		{"有 mixed-port 就优先走它", "openvpn", false, 1234, 1234, true},
		{"原生 OpenVPN 无 mixed-port 跳过", "openvpn", true, 0, 0, false},
		{"分应用排除自身且非 OpenVPN 跳过（不写本地 CN IP）", "", false, 0, 0, false},
		{"socket 在隧道内允许直连", "", true, 0, 0, true},
		{"Psiphon 排除自身同样跳过", "psiphon", false, 0, 0, false},
		{"订阅模式 socket 不在隧道但 mixed-port 可用", "sub", false, 2233, 2233, true},
	}
	for _, c := range cases {
		port, ok := exitMetaProxyPort(c.egress, c.hostInTunnel, c.mixedPort)
		if port != c.wantPort || ok != c.wantOK {
			t.Fatalf("%s：得到 (%d, %v)，期望 (%d, %v)", c.name, port, ok, c.wantPort, c.wantOK)
		}
	}
}

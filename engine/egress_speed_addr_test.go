package engine

import "testing"

// 0.2.193：出口测速必须优先走 mixed-port。
//
// 真机 0.2.192 第一轮，三个 `198.18.0.1:xxxxx --> speed.cloudflare.com:443`
// 全是 tun 源地址 —— 跑的是 Java 兜底路径，说明引擎那条返回了 0。原因就是它
// 用了 SocksAddr()（自研链路用户 SOCKS），而 WARP + 原生 OpenVPN 模式下出口
// 由 mihomo 的 openvpn-exit 提供，自研那条链根本没有这个出口。
// mixed-port 才是已被证明能用的那条（`[engine] 出口 IP 已补全` 经它查回来）。
func TestEgressSpeedProxyAddrPrefersMixedPort(t *testing.T) {
	addr, kind := egressSpeedProxyAddr(41645, "127.0.0.1:33569")
	if addr != "127.0.0.1:41645" {
		t.Fatalf("必须优先 mixed-port，实际 %q", addr)
	}
	if kind != "mixed-port" {
		t.Fatalf("种类要写清楚，实际 %q", kind)
	}
}

// mixed-port 还没起来（0）时退回会话 SOCKS，别直接判死。
func TestEgressSpeedProxyAddrFallsBackToSession(t *testing.T) {
	addr, kind := egressSpeedProxyAddr(0, "127.0.0.1:33569")
	if addr != "127.0.0.1:33569" || kind != "会话 SOCKS" {
		t.Fatalf("该退回会话 SOCKS，实际 (%q, %q)", addr, kind)
	}
}

// 两个都没有 → 空地址，调用方据此落「跳过」而不是去拨一个假端口。
func TestEgressSpeedProxyAddrNone(t *testing.T) {
	for _, c := range []struct {
		mixed int
		socks string
	}{
		{0, ""},
		{0, "127.0.0.1:0"},    // 引擎没连上时的填值
		{0, "127.0.0.1"},      // 没有端口
		{-1, "127.0.0.1:abc"}, // 端口不是数字
	} {
		if addr, kind := egressSpeedProxyAddr(c.mixed, c.socks); addr != "" || kind != "" {
			t.Errorf("mixed=%d socks=%q 该判「没有可用代理」，实际 (%q, %q)",
				c.mixed, c.socks, addr, kind)
		}
	}
}

// mixed-port 为负数（异常填值）时不能拼出 "127.0.0.1:-1" 这种地址。
func TestEgressSpeedProxyAddrRejectsNegativeMixed(t *testing.T) {
	addr, _ := egressSpeedProxyAddr(-1, "127.0.0.1:33569")
	if addr != "127.0.0.1:33569" {
		t.Fatalf("负 mixed-port 应被丢掉，实际 %q", addr)
	}
}

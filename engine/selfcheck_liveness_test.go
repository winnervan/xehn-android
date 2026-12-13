package engine

// DNS 自诊的「先问一句链路还在不在」（0.2.177）。
//
// 真机 0.2.176 的原文（这条用例防的就是它再出现）：
//
//	[tunnel] [mihomo] Closing outdated proxy [openvpn-exit] … Device closed
//	[selfcheck] DNS 自诊 查询 speed.cloudflare.com：198.18.0.2:53→无应答（超时） · … · 宿主栈→超时
//	[selfcheck] DNS 自诊判读：hijack 没接住 tun 网内 DNS（198.18.0.2:53 无应答）…
//
// 用户刚点断开、mihomo 已经关了，三条查询当然全超时 —— 结论却写成了
// 「0.2.175 的 hijack 没生效」。一个已经不存在的前提，比不判更坏。

import (
	"net"
	"testing"
	"time"
)

// TestSelfcheckLiveness 守「通/不通」两档都判得准。
//
// 判错任何一档都有代价：
//   - 把「不通」判成「通」→ 自诊照旧在断线时下假结论（本条用例要防的事）；
//   - 把「通」判成「不通」→ 好好的一轮也不判 DNS 了，等于这一版白改。
func TestSelfcheckLiveness(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("本机开不了监听: %v", err)
	}
	addr := ln.Addr().String()
	if !hostStackReachableInTunnel(addr, 2*time.Second) {
		t.Fatalf("本地监听着的 %s 应判成可达", addr)
	}
	ln.Close()
	// 端口关掉后：连接会被拒（不是超时），也必须判成不可达。
	if hostStackReachableInTunnel(addr, time.Second) {
		t.Fatalf("已关闭的 %s 不该判成可达", addr)
	}
	if hostStackReachableInTunnel("127.0.0.1:1", 500*time.Millisecond) {
		t.Fatal("127.0.0.1:1 不该判成可达")
	}
}

// TestSelfcheckLivenessAddrIsLiteralIP 守「问句不用域名」。
//
// 自诊要回答的正是「DNS 好不好」，前置问句一旦用域名，DNS 一坏就连问句都
// 超时，于是永远跳过 —— 那时真正的 DNS 故障再也查不出来。
func TestSelfcheckLivenessAddrIsLiteralIP(t *testing.T) {
	host, _, err := net.SplitHostPort(selfcheckLivenessAddr)
	if err != nil {
		t.Fatalf("selfcheckLivenessAddr 不是 host:port：%q", selfcheckLivenessAddr)
	}
	if net.ParseIP(host) == nil {
		t.Fatalf("前置问句必须用字面 IP（否则 DNS 一坏就问不出去），实际 %q", host)
	}
	if selfcheckLivenessTimeout <= 0 || selfcheckLivenessTimeout > 3*time.Second {
		t.Fatalf("问句超时 %v 不合理：太长会把自检拖长，太短会把慢链路判死", selfcheckLivenessTimeout)
	}
}

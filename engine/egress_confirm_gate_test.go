package engine

import (
	"strings"
	"testing"
)

// TestEgressMixedPortConfirmGate 钉住「全灭之后要不要再烧一个窗口做复核」（0.2.181）。
//
// 依据（0.2.180 真机两轮，各 51s）：
//
//	[tunnel] OpenVPN 出口：中继 jp-126.47.113.94-1982 未能起来（出口在 20s 内没能开始转发: Timeout）
//	[tunnel] OpenVPN 出口：中继 jp-175.177.44.198-1836 未能起来（…）
//	[tunnel] OpenVPN 出口：中继 jp-131.147.41.6-1195 未能起来（…）
//	[tunnel] 并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
//	[tunnel] OpenVPN 出口握手中…（17s，第 3 次）
//	[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发 … 耗时=51.5s
//
// 那一整轮里**一条 `handshake complete` 都没有** —— 复核只能得出同一个结论。
func TestEgressMixedPortConfirmGate(t *testing.T) {
	cases := []struct {
		name          string
		knowsEvidence bool
		sawHandshake  bool
		delayBroken   bool
		want          bool
	}{
		// 没有观察口（订阅模式）：保持 0.2.174 旧行为，照做复核。
		{"没有观察口", false, false, false, true},
		{"没有观察口但已握手", false, true, false, true},
		// 有观察口、见过握手/保活：这正是 0.2.174 要救的形状（delay 测不出）。
		{"见过握手", true, true, false, true},
		// 有观察口、一条都没握上：复核没有依据，白烧一个窗口。
		{"一条都没握上", true, false, false, false},
		// 0.2.186：delay 检测自己报错 = 探测废了，不是链路死，仍值得复核。
		{"delay 检测报错", true, false, true, true},
		{"delay 报错且已握手", true, true, true, true},
	}
	for _, c := range cases {
		if got := egressMixedPortConfirmAllowed(c.knowsEvidence, c.sawHandshake, c.delayBroken); got != c.want {
			t.Errorf("%s：应为 %v，实际 %v", c.name, c.want, got)
		}
	}
}

// TestOpenVPNWatchHandshakeEvidence 钉住「哪几句算出口握手过」。
func TestOpenVPNWatchHandshakeEvidence(t *testing.T) {
	yes := []string{
		"[mihomo] [OpenVPN](openvpn-exit~2) handshake complete: prefixes=[10.211.1.45/32] routes=[] peer-id=16777215 dns=[10.211.254.254 8.8.8.8] redirect=true block-ipv6=false",
		"[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle",
		"[mihomo] [OpenVPN](openvpn-exit) sent ping packet after 10s idle",
	}
	for _, line := range yes {
		if !openvpnHandshakeLine(line) {
			t.Errorf("这句是「出口还活着」的证据，必须认出来：%q", line)
		}
	}
	no := []string{
		"[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m45s",
		"[mihomo] Closing outdated proxy [openvpn-exit~1]",
		"[mihomo] [WG](warp-base) peer(x) - Received handshake response",
		"[tunnel] OpenVPN 出口：中继 jp-1.2.3.4-1195 未能起来（出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）",
		"",
	}
	for _, line := range no {
		if openvpnHandshakeLine(line) {
			t.Errorf("这句不是握手证据：%q", line)
		}
	}

	// 观察器状态：没看过日志时为 false；看过一行保活后为 true；nil 安全。
	var nilWatch *openvpnWatch
	if nilWatch.everHandshook() {
		t.Fatal("nil watch 的 everHandshook 必须是 false（=没有证据）")
	}
	w := newOpenVPNWatch(func(string) {}, func(string) {})
	if w.everHandshook() {
		t.Fatal("新建的 watch 还没见过握手，应为 false")
	}
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle")
	if !w.everHandshook() {
		t.Fatal("见过保活之后必须为 true")
	}
	// 死亡行不许把证据清掉：它证明的是「这条出口现在死了」，不是「从没握过手」。
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m45s")
	if !w.everHandshook() {
		t.Fatal("死亡行不该抹掉「曾经握过手」这个事实")
	}
}

// TestOpenVPNDelayBrokenDetector 钉住「哪段错误是 delay 检测自己废了」（0.2.186）。
//
// 真机 0.2.185 第 3 个节点原文：
//
//	[tunnel] OpenVPN 出口：中继 jp-133.32.180.119-5642 未能起来
//	         （出口在 8s 内没能开始转发: An error occurred in the delay test → https://1.1.1.1/cdn-cgi/trace）
func TestOpenVPNDelayBrokenDetector(t *testing.T) {
	if !openvpnDelayBroken("出口在 8s 内没能开始转发: An error occurred in the delay test → https://1.1.1.1/cdn-cgi/trace") {
		t.Fatal("delay 检测报错必须认出来：它说明探测废了，不是链路死")
	}
	for _, msg := range []string{
		"出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/",
		"出口在 20s 内没能开始转发: https://8.8.8.8/ → Timeout",
		"出口拒绝登录: openvpn authentication failed: AUTH_FAILED",
		"",
	} {
		if openvpnDelayBroken(msg) {
			t.Errorf("这不是 delay 检测报错，不该拿它当复核依据：%q", msg)
		}
	}
}

// TestOpenVPNAuthFailedIsDiagnosticOnly 钉住「凭据被拒只计数、不记失败记忆」（0.2.188）。
//
// 真机原文（没有出口名，分不清是哪条）：
//
//	[mihomo] [TCP] dial 订阅出口 (match Match/) 198.18.0.1:58… --> www.google.com:443
//	         error: make OpenVPN handshake: openvpn authentication failed: AUTH_FAILED
//
// 所以它不能写进 openvpnWatch.dead（那会把「对不上节点」的行也变成失败记忆），
// 但次数要留出来：它是「同源并发登录」的唯一线索。
func TestOpenVPNAuthFailedIsDiagnosticOnly(t *testing.T) {
	var lines []string
	marked := 0
	w := newOpenVPNWatch(func(s string) { lines = append(lines, s) }, func(string) { marked++ })

	for i := 0; i < 5; i++ {
		w.observe("[mihomo] [TCP] dial 订阅出口 (match Match/) 198.18.0.1:5000" +
			" --> www.google.com:443 error: make OpenVPN handshake: openvpn authentication failed: AUTH_FAILED")
	}
	if got := w.authFailSummary(); got == "" || !strings.Contains(got, "5 次凭据被拒") {
		t.Fatalf("小结应写 5 次凭据被拒，实际 %q", got)
	}
	if marked != 0 {
		t.Fatalf("AUTH_FAILED 不许写失败记忆（分不清是哪条出口），实际记了 %d 次", marked)
	}
	if n := len(lines); n != 3 {
		t.Fatalf("只报前三次（避免刷屏），实际 %d 行：%v", n, lines)
	}
	// 没有 AUTH_FAILED 的会话不该有这一行。
	clean := newOpenVPNWatch(func(string) {}, func(string) {})
	if got := clean.authFailSummary(); got != "" {
		t.Fatalf("一次都没有时不该打小结，实际 %q", got)
	}
}

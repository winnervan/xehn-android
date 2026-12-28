package engine

// 「复核数据面之前不许把链路自己掐断」这条不变量（0.2.152）。
//
// 真机 2026-12-11 20:5x（0.2.151）日志原文：
//
//	[OpenVPN](openvpn-exit~1) handshake complete: prefixes=[10.211.1.81/32] …
//	OpenVPN 出口：中继 jp-138.64.97.146-21635 预热通过（第 2 个候选先到）
//	[OpenVPN](openvpn-exit~1) OpenVPN link closed while reading packet:
//	    read udp [::]:52568: use of closed network connection: wait for soft reset
//	OpenVPN 出口：中继 jp-138.64.97.146-21635 握手成功但数据不通
//	    （trace(IP) Get "https://1.1.1.1/cdn-cgi/trace": EOF；ipinfo.io: EOF；
//	      ip-api: HTTP 502；cdn-cgi/trace: EOF），继续等其它候选
//
// 第二行到第四行之间只差一次 `subout.CloseAllConnections(apiPort)`：DELETE
// /connections 把**刚验证通过的 openvpn 长连接**一起断掉，链路进入软重置，
// 复核恰好落在重置窗口里 → 四个源全灭 → 健康中继被判死。同一个中继在第二次
// 连接里跑到了 969 KB/s。
//
// 这条教训在 reselectFrontByBandwidth 那边已经有守卫（0.2.86 真机根因，见
// subfront_guard_test.go）。现在把同一条不变量钉到 verifyNativeOpenVPNEgress 上，
// 免得以后有人为了「让新出口立刻生效」又把这一行加回来。

import (
	"os"
	"strings"
	"testing"
)

func TestEgressProbeVerifyNoReset(t *testing.T) {
	data, err := os.ReadFile("egress_native_openvpn_connect.go")
	if err != nil {
		t.Fatalf("读不到 egress_native_openvpn_connect.go：%v", err)
	}
	src := string(data)
	const sig = "func (b *warpBackend) verifyNativeOpenVPNEgress("
	i := strings.Index(src, sig)
	if i < 0 {
		t.Fatal("找不到 verifyNativeOpenVPNEgress")
	}
	body := src[i:]
	if end := strings.Index(body, "\n}\n"); end > 0 {
		body = body[:end]
	}
	if strings.Contains(body, "subout.CloseAllConnections(") {
		t.Fatal("verifyNativeOpenVPNEgress 里又清连接了：DELETE /connections 会把" +
			"刚预热通过的那条 openvpn 长连接一起断掉（链路软重置 → 复核全灭 → " +
			"健康中继被判死，0.2.151 真机日志）")
	}
	// 反向断言：它必须真的去做数据面复核，不能因为「怕误判」干脆不验。
	// 0.2.232 起连接期复核是 1s 快判（confirmEgressDataPlaneQuick）：
	// 超时先放行，后台补校验；快判本身仍是消费同一份 trace 定性。
	if !strings.Contains(body, "confirmEgressDataPlaneQuick(") {
		t.Fatal("verifyNativeOpenVPNEgress 不再复核数据面了：预热通过 ≠ 真的在转发" +
			"（0.2.136 的教训）")
	}
}

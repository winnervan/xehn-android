package subout

// 前置 wireguard 出站的 keepalive 必须**小于** mihomo 的重握手阈值（0.2.154）。
//
// 真机日志（2026-12-11 22:0x，0.2.153）里前置每 15 秒抖一次：
//
//	[WG](warp-base) peer(…) - Retrying handshake because we stopped hearing back after 15 seconds
//	[WG](warp-base) peer(…) - Received handshake response
//	[OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m32s
//
// 而同一批候选在别的轮次能跑出 500–700 KB/s —— 差别就在「拨号时前置是否正在重握」。
// 空闲期（连接/预热阶段没有用户流量）只有 keepalive 能维持对端「听得见我们」，
// 所以 keepalive 一旦 ≥ 15 秒，重握手就变成了必然事件。
//
// 这条用例不是「测数字」，是钉住那个**约束关系**：以后有人把它改回 25（Cloudflare
// 文档里的常见值）时必须先看到这里的理由。

import "testing"

func TestWarpBaseKeepaliveBelowHandshakeRetry(t *testing.T) {
	// mihomo 的 wireguard 实现在 15 秒没收到对端任何字节时重握手（见上面日志原文）。
	const retryThresholdSeconds = 15
	if warpBaseKeepalive >= retryThresholdSeconds {
		t.Fatalf("前置 keepalive %ds ≥ mihomo 重握手阈值 %ds：空闲期必然每 %ds 重握一次，"+
			"正在拨号的 openvpn 出站会被反复打断（三个中继同时 Timeout）",
			warpBaseKeepalive, retryThresholdSeconds, retryThresholdSeconds)
	}
	if warpBaseKeepalive <= 0 {
		t.Fatalf("前置 keepalive 必须是正数，实际 %d", warpBaseKeepalive)
	}

	out, err := renderWARPBase(&WARPBase{
		PrivateKey: "priv", PeerPublicKey: "pub", Address4: "172.16.0.2/32",
		Endpoint: "8.8.8.8:2408", MTU: 1280,
	})
	if err != nil {
		t.Fatalf("renderWARPBase: %v", err)
	}
	got, ok := out["persistent-keepalive"].(int)
	if !ok {
		t.Fatalf("渲染结果里没有 persistent-keepalive：%v", out)
	}
	if got != warpBaseKeepalive {
		t.Fatalf("渲染出的 keepalive %d ≠ 常量 %d（渲染侧又写了一遍硬编码？）", got, warpBaseKeepalive)
	}
}

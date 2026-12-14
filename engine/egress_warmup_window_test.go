package engine

import "testing"

// TestNativeWarmupWindowFor 钉住「窗口按候选数给」（0.2.183）。
//
// 真机 0.2.182 第 2 轮：候选只有 1 个，却仍烧满 20s 窗口 + 收尾，失败轮 27.2s：
//
//	[tunnel] WARP 模式：OpenVPN 出口候选 1 个（首选 kr-125.141.9.212-50366 + 0 个备选中继）
//	[tunnel] OpenVPN 出口：中继 kr-125.141.9.212-50366 未能起来（出口在 20s 内没能开始转发: Timeout）
//	[diag]   连接结束（成功=false） … 耗时=27.2s
//
// 并行预热的 20s 是为「谁先到就用谁」服务的；只有 1 个候选时不存在这件事。
func TestNativeWarmupWindowFor(t *testing.T) {
	if got := nativeWarmupWindowFor(0); got != nativeOpenVPNWarmupWindowSolo {
		t.Errorf("0 个候选应为短窗 %v，实际 %v", nativeOpenVPNWarmupWindowSolo, got)
	}
	if got := nativeWarmupWindowFor(1); got != nativeOpenVPNWarmupWindowSolo {
		t.Errorf("单候选应为短窗 %v（等满 20s 没有「先到」可言），实际 %v",
			nativeOpenVPNWarmupWindowSolo, got)
	}
	for _, n := range []int{2, 3, 5} {
		if got := nativeWarmupWindowFor(n); got != nativeOpenVPNWarmupWindow {
			t.Errorf("%d 个候选应为满窗 %v，实际 %v", n, nativeOpenVPNWarmupWindow, got)
		}
	}
	if nativeOpenVPNWarmupWindowSolo >= nativeOpenVPNWarmupWindow {
		t.Fatalf("单候选窗口 %v 不该 ≥ 满窗 %v", nativeOpenVPNWarmupWindowSolo, nativeOpenVPNWarmupWindow)
	}
	if nativeOpenVPNWarmupWindowSolo <= nativeOpenVPNWarmupWindowDead {
		t.Logf("提示：单候选窗 %v 与「刚失败过」的短窗 %v 接近（可以接受，二者含义不同）",
			nativeOpenVPNWarmupWindowSolo, nativeOpenVPNWarmupWindowDead)
	}
}

// TestOpenVPNAuthFailedDetector 钉住「哪段错误是凭据被拒」。
//
// 逐字取自真机 0.2.182：
//
//	[tunnel] [mihomo] [TCP] dial 订阅出口 (match Match/) 198.18.0.1:57500 --> obus-dc20123-cn.heytapmobi.com:443
//	         error: make OpenVPN handshake: openvpn authentication failed: AUTH_FAILED
func TestOpenVPNAuthFailedDetector(t *testing.T) {
	yes := []string{
		"openvpn authentication failed: AUTH_FAILED",
		"AUTH_FAILED",
		"make OpenVPN handshake: openvpn authentication failed: AUTH_FAILED",
	}
	for _, msg := range yes {
		if !openvpnAuthFailed(msg) {
			t.Errorf("这句是凭据被拒，必须立刻放弃候选：%q", msg)
		}
	}
	no := []string{
		"Timeout",
		"出口在 20s 内没能开始转发: https://8.8.8.8/ → Timeout",
		"Read timed out",
		"",
	}
	for _, msg := range no {
		if openvpnAuthFailed(msg) {
			t.Errorf("这不是凭据被拒，不该立刻放弃：%q", msg)
		}
	}
}

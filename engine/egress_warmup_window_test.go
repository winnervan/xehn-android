package engine

import (
	"testing"
	"time"
)

// TestNativeWarmupWindowFor 钉住「窗口怎么给」——**0.2.211 起单候选也给满窗**。
//
// 历史：0.2.183 把单候选压到 12s（`nativeOpenVPNWarmupWindowSolo`），依据是
// 「只有 1 个候选时不存在『谁先到』，等满 20s 只等于把失败轮拖长」：
//
//	[tunnel] WARP 模式：OpenVPN 出口候选 1 个（首选 kr-125.141.9.212-50366 + 0 个备选中继）
//	[tunnel] OpenVPN 出口：中继 kr-125.141.9.212-50366 未能起来（出口在 20s 内没能开始转发: Timeout）
//	[diag]   连接结束（成功=false） … 耗时=27.2s
//
// 那个理由只在「这个候选反正要失败」时成立，漏了另一半：**单候选一超时，整轮就是
// 彻底失败**，没有第二个候选能接。而 0.2.160 定 20s 的依据正是「成功轮最慢 15.7s
// 才预热通过」——12s 比这个观测值还短，结构上就会丢掉本该成功的节点。
//
// 真机 2026-12-16 08:0x（0.2.210）正是这样死的：
//
//	[tunnel] WARP 模式：OpenVPN 出口候选 1 个（首选 kr-183.101.245.95-44110 + 0 个备选中继）
//	[tunnel] 中继 kr-183.101.245.95-44110 未能起来（出口在 12s 内没能开始转发: Timeout）
//	[engine] 连接失败: 试了 1 个 OpenVPN 中继都没能开始转发
//
// 该轮前置上游 5525 KB/s、心跳正常，纯粹是窗口不够。
func TestNativeWarmupWindowFor(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 5} {
		if got := nativeWarmupWindowFor(n); got != nativeOpenVPNWarmupWindow {
			t.Errorf("%d 个候选拿到 %v，期望满窗 %v：唯一候选超时等于整轮失败，没有备选可退",
				n, got, nativeOpenVPNWarmupWindow)
		}
	}
	// 满窗必须覆盖 0.2.160 的观测值（成功轮最慢 15.7s），否则结构上会丢节点。
	if nativeOpenVPNWarmupWindow <= 15*time.Second+700*time.Millisecond {
		t.Fatalf("满窗 %s 没覆盖「最慢 15.7s」这条实测", nativeOpenVPNWarmupWindow)
	}
	// 「刚失败过」的短窗仍然是独立的、更短的一档 —— 那一条判据没变（0.2.210）。
	if nativeOpenVPNWarmupWindowDead >= nativeOpenVPNWarmupWindow {
		t.Fatalf("「刚失败过」的短窗 %s 不小于满窗 %s", nativeOpenVPNWarmupWindowDead, nativeOpenVPNWarmupWindow)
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

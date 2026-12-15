package engine

import (
	"strings"
	"time"
)

// openvpnExitWarmupFailure 判断「住宅出口这次失败值不值得降级成纯 WARP」（0.2.207）。
//
// 纯函数，便于用例钉住。**只认「中继没能在窗口内开始转发」这一类** ——
// 其余失败降级没有意义甚至有害：
//
//	账号坏了 / 端点全不通  → 降级到纯 WARP 一样连不上，白等一轮；
//	系统 tun 已失效        → fd 已经不归我们了，纯 WARP 也拿不到 tun；
//	用户点了断开 / 取消    → 更不该接着连；
//	配置渲染失败           → 是本机问题，跟出口无关。
//
// 真机依据（0.2.205，2026-12-15 21:0x）7 次连接 4 次失败，其中这几次都是
// 「前置健康、中继没起来」：
//
//	[tunnel] [front] 前置小结：心跳 4/4 通（最长连续失败 0 次）
//	[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发
//	         （最后一个错误：出口在 8s 内没能开始转发: Timeout → http://1.1.1.1/）
//
// 那种情况下降级能立刻给用户一条能用的链路（WARP），而不是什么都没有。
func openvpnExitWarmupFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// 明确的「不该降级」先挡掉：这些降级也救不回来。
	for _, m := range []string{
		"系统 tun 已失效",
		"已取消",
		"context canceled",
		"配置解析失败",
		"分配本地端口失败",
		"没有可用的 OpenVPN",
		"缺少官方 Psiphon",
		"只能选一个",
	} {
		if strings.Contains(msg, m) {
			return false
		}
	}
	// 只有「中继确实试过了、但没一个开始转发」才算。
	for _, m := range []string{
		"都没能开始转发",
		"没能开始转发",
		"没能起来",
	} {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// openvpnWarmupWorthMarking 报告「这次预热失败够不够格写进失败记忆」（0.2.210）。
//
// 纯函数。判据只有一条：**这条候选是不是拿到了「像样的窗口」**。
//
// 真机 2026-12-16 07:1x 的日志里，14 次连接只有 3 次成功，失败里有
// **35 次卡在 8s**（短窗）、17 次卡在 20s（满窗）、3 次 12s。那 35 次几乎全是
// 同一个自我实现的循环：
//
//	满窗失败一次 → 写进失败记忆 → 下次只给 8s 短窗 → 8s 内超时 → 又写一次记忆
//
// 而同一份日志里成功轮的中继是 8–10s 才预热完的（第 3 个候选正好在「已等待 10s」
// 那一刻通过）—— 短窗里超时几乎什么都没证明。
//
// 不记之后，这些节点在记忆 TTL（10 分钟）到期后会重新拿到满窗，循环就断开了。
func openvpnWarmupWorthMarking(window time.Duration) bool {
	// 只有比「短窗」更长的窗口才说明这条候选真的被给过机会。
	return window > nativeOpenVPNWarmupWindowDead
}

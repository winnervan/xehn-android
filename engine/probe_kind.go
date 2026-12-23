package engine

import (
	"regexp"
	"strconv"
	"strings"
)

// probeKind 是一次节点探测失败的**性质**。
//
// 为什么要把「失败」拆开（2026-12-09 真机日志，124 个 VPN Gate 节点一轮测速）：
//
//	OpenVPN 握手失败: read hard reset response after 0 retransmits:
//	                 context deadline exceeded        ← 48 个
//	OpenVPN 握手失败: openvpn authentication failed: AUTH_FAILED   ← 若干
//	握手成功 …                                        ← 76 个
//
// 这 48 个当时被一律算成「未判定（前置未接通）」。但同一轮里 76 个节点经**同一条**
// WARP 前置连得好好的 —— 前置显然通了，没通的是那些节点自己：TCP 连上了，但我们
// 的硬复位包一次都没被回。把它们记成「前置问题」有两个代价：
//
//  1. 它们不进任何记忆，于是每一轮都再花 12s 去等一次「不会来的回音」；
//  2. 日志写着「前置未接通」，用户据此去换前置/换端点，方向是错的。
//
// 反过来也不能一律判死：`after 11 retransmits` 说明传输层还在重传，是我们自己
// 的时间预算到了，那种必须继续留在「未判定」。所以判据按**重传次数**分：
// 0 次 = 对面没应声；≥1 次 = 我们没等够。
type probeKind int

const (
	// probeKindOK 不是失败。
	probeKindOK probeKind = iota
	// probeKindUnderlay：外层就没拨出去（前置没通 / SOCKS 不支持 UDP）。
	// 节点的真实状态未知。
	probeKindUnderlay
	// probeKindAuth：节点明确拒绝（AUTH_FAILED）—— 真死。
	probeKindAuth
	// probeKindNoReply：TCP 通了，但硬复位包 0 次重传都没回音 —— 节点不应声。
	probeKindNoReply
	// probeKindRetransmit：重传 ≥1 次后超时 —— 链路慢或丢包，不是节点的结论。
	probeKindRetransmit
	// probeKindLocal：本地会话/socket 失效（closed network / network unreachable）。
	// 既不是节点的结论，也不该摘 WARP 端点；0.2.226 新增。
	probeKindLocal
	// probeKindOther：其余（例如没有重传计数的纯 deadline）。
	probeKindOther
)

func (k probeKind) String() string {
	switch k {
	case probeKindOK:
		return "ok"
	case probeKindUnderlay:
		return "underlay"
	case probeKindAuth:
		return "auth"
	case probeKindNoReply:
		return "no-reply"
	case probeKindRetransmit:
		return "retransmit"
	case probeKindLocal:
		return "local"
	default:
		return "other"
	}
}

var retransmitCountRe = regexp.MustCompile(`after ([0-9]+) retransmits?\b`)

// classifyProbeError 把 ProbeOpenVPNSpeed 的错误文本归类。纯函数，便于单测。
func classifyProbeError(msg string) probeKind {
	if msg == "" {
		return probeKindOK
	}
	// 本地会话/socket 失效优先于其它分类：这类错误来自我们自己这一侧，既不是
	// 节点的结论，也不该把 WARP 端点摘掉（0.2.226）。
	if isLocalSessionFailure(msg) {
		return probeKindLocal
	}
	// 孤立 operation not permitted 归「未判定」：不进节点失败记忆、不计账号 streak，
	// 但调用方仍按未判定处理（不免节点名额，可能是系统 VPN 权限问题）。
	if isAmbiguousLocalFailure(msg) {
		return probeKindOther
	}
	// 外层拨号失败：这些串来自我们自己的包装（见 dialOpenVPNOnce），
	// 出现即代表「没拿到节点的结论」。
	for _, s := range []string{
		"连接节点失败",
		"未开启 UDP 转发",
		"UDP ASSOCIATE",
		"订阅模式下只支持 TCP",
	} {
		if strings.Contains(msg, s) {
			return probeKindUnderlay
		}
	}
	if strings.Contains(msg, "AUTH_FAILED") || strings.Contains(msg, "authentication failed") {
		return probeKindAuth
	}
	if m := retransmitCountRe.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n == 0 {
			return probeKindNoReply
		}
		return probeKindRetransmit
	}
	// 没有重传计数但有 deadline：保守归到 retransmit 一档（不进记忆）。
	if strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "timeout") {
		return probeKindRetransmit
	}
	return probeKindOther
}

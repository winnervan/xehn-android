package engine

import (
	"context"
	"errors"
	"strings"
)

// 本文件判断「一次连接失败该不该算到本机 WARP 账号头上」。
//
// 背景：账号失效的兜底逻辑是「连续两次整体失败就删掉本地账号缓存，下次重新注册」。
// 这个兜底本身必要 —— Cloudflare 注销设备后，用旧凭据握手会一直失败，表象和
// 「网络不通」完全一样。但**判据必须精准**，否则会把「节点/中继的事」算成账号的事，
// 表现就是用户说的「每次启动都在重新注册一台新设备」。
//
// 真机 0.2.193（2026-12-15 05:xx）原文，一次会话里连着丢了三次账号：
//
//	[tunnel] [front] 前置小结：心跳 4/4 通（最长连续失败 0 次），内核自报重握手 0 次
//	[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发
//	         （最后一个错误：出口在 20s 内没能开始转发: Timeout → http://1.1.1.1/）
//	[tunnel] 连续 2 次连接失败，已重置本地 WARP 账号；下次连接会自动重新注册
//
// 前置心跳 4/4 通已经证明账号是好的（账号坏了连握手都握不上），失败的是 OpenVPN
// 中继的数据面。而旧判据写的是 `strings.Contains(err.Error(), "OpenVPN 节点")`
// —— 真实错误文本是 **「OpenVPN 中继」**，一个字之差，这条排除永远匹配不上，
// 于是三次「中继起不来」被记成三次账号失败。
//
// 现在把判据收成一个纯函数，用真机原文钉住，避免再出现「措辞改了、判据没跟上」。

// accountFailureExcludeMarkers 是「不该算账号失败」的错误文本片段。
//
// 每一条都对应一种**已经证明账号没问题**的失败形态：
//
//   - 建立 tun 失败：隧道已经通了，账号是好的。
//   - 用户点断开：context.Canceled。
//   - OpenVPN 节点/中继：节点自己的问题。「节点」和「中继」两种措辞都要收 ——
//     旧代码只收「节点」，漏掉了真实错误里的「中继」。
//   - Psiphon：赛风出口自己的事。
//   - 可用端点：外层已经上线、只是内层端点没握上（见 2026-11-11 真机日志）。
//   - 出口在 … 内没能开始转发：数据面没起来，账号无关。
var accountFailureExcludeMarkers = []string{
	"OpenVPN 节点",
	"OpenVPN 中继",
	"Psiphon",
	"可用端点",
	"没能开始转发",
	"没有可用的 OpenVPN",
	// 注册失败（0.2.230）：注册打的是 Cloudflare 的登记接口，超时/被墙与
	// 「本地那份凭据还有没有效」无关。把它算成账号失败的话，连续两轮注册
	// 超时就会把本地旧凭据删掉 —— 正是用户明确不接受的「注册失败重置账号」。
	"注册 WARP 账号失败",
	"MASQUE 注册失败",
	"注册前置专用账号失败",
	"注册失败",
}

// accountRelatedFailure 报告「这条连接失败该不该计入账号失败连击」。
//
// canceled 单独传进来而不是靠文本匹配：`context.Canceled` 的字符串是英文
// "context canceled"，用户点断开时最常见的路径就是它。
func accountRelatedFailure(msg string, canceled bool) bool {
	if canceled {
		return false
	}
	if msg == "" {
		return true
	}
	// 控制器和旧后端可能只返回文本，已经丢失原始的超时错误。
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "deadline exceeded") || strings.Contains(msg, "超时") ||
		strings.Contains(msg, "前置交接后数据面不通") {
		return false
	}
	for _, s := range accountFailureExcludeMarkers {
		if strings.Contains(msg, s) {
			return false
		}
	}
	return true
}

// 清除首次恢复标记前先归因。超时不是凭据失效的证据，连续发生在 30s
// 恢复窗口之外也不能清账号；只有连续两次账号故障才重置。
func (b *warpBackend) finishAccountAttempt(err error) bool {
	var timeout interface{ Timeout() bool }
	count := err != nil && !b.inLocalRecoveryGrace() &&
		!errors.Is(err, errTunEstablish) && !errors.Is(err, errWarpBaseNoDataPlane) &&
		!errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &timeout) && timeout.Timeout()) &&
		!b.localFailureBlocksAccount(err.Error()) &&
		accountRelatedFailure(err.Error(), errors.Is(err, context.Canceled))
	b.mu.Lock()
	b.recoveryAttemptActive = false
	if count {
		b.accountFailStreak++
	} else {
		b.accountFailStreak = 0
	}
	reset := b.accountFailStreak >= 2
	b.mu.Unlock()
	return reset && b.resetWARPAccount()
}

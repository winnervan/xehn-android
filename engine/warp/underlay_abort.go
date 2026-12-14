package warp

import (
	"strings"
	"sync/atomic"
	"time"
)

// 本文件解决一件事：**有些上游失败不该重试**。
//
// 真机 0.2.193（2026-12-15 03:1x）冷启动那一段，在同一个「没有网络」的时间窗里，
// 代码把整条阶梯（awg → wg → masque → masque-h2）跑了 4 轮、每轮 3 次重建，
// 其中 masque-h2 每一轮都撞同一堵墙：
//
//	[vpngate] masque-h2 上游失败：MASQUE 在 15s 内没有可用端点（试了 11 次，
//	  最后拨号错误：MASQUE(h2) 建流失败：https://cloudflareaccess.com 被拒：
//	  connect-ip: failed to send request: Connect "https://cloudflareaccess.com":
//	  x509: no valid chains built: remote endpoint has a different public key
//	  than what we trust in config.json）
//
// 这条错误是**本机 config.json 里钉的公钥**和 Cloudflare 当前端点对不上。换 IP、
// 换端口、等下一条网络都不会让它变好 —— 它跟「网络通不通」无关。日志里它一共出现
// 40+ 次，每次都在真花时间。
//
// 另一类是「根本没有网络」：
//
//	[vpngate] masque 上游失败：MASQUE 注册失败: POST /reg: ... dial tcp:
//	  lookup api.cloudflareclient.com: no such host
//
// `no such host` 说明 DNS 层完全不通。这时 awg/wg/masque 全都注定失败，
// 继续换协议只是在用超时堆时间。用户看到的是「刷新节点转了好几分钟然后失败」。

// masquePinFailure 判断一条错误是不是「MASQUE 证书钉扎不匹配」。
//
// 纯函数，便于用例钉住：这两种文本来自 crypto/x509 与我们的 connect-ip 包装，
// 都是**配置层**的确定性失败，重试无意义。
func masquePinFailure(msg string) bool {
	if msg == "" {
		return false
	}
	for _, s := range []string{
		// 钉扎的公钥与远端证书不一致（config.json 里的 pin 过期）。
		"a different public key than what we trust",
		// 钉扎公钥的算法本进程不支持（Ed25519 等），同样是配置问题。
		"cannot verify signature: algorithm unimplemented",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// noNetworkFailure 判断一条错误是不是「本机此刻没有可用网络」。
//
// 判据刻意只用**解析/路由层**的几种文本：它们出现时，换成任何协议、任何端点、
// 任何端口都一样失败。业务层错误（握手超时、被拒、AUTH_FAILED）不算 ——
// 那些恰恰是换端点可能翻盘的。
func noNetworkFailure(msg string) bool {
	if msg == "" {
		return false
	}
	for _, s := range []string{
		"no such host",                         // DNS 完全不可用
		"network is unreachable",               // 没有默认路由（飞行模式 / 无 SIM 数据）
		"no route to host",                     // 同上，部分内核用这个文本
		"Temporary failure in name resolution", // glibc 风格的 DNS 失败
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// masquePinFailWindow 是「MASQUE 钉扎失败后多久不再试它」。
//
// 取 30 分钟：钉扎信息来自本机 config.json，进程内**不会自己变好**；但要给
// 「用户中途换了网络 / 换了配置」留一条出路，所以不用进程级永久标记。
// 真机那一次 4 轮阶梯全部落在 30 分钟内，这个窗口足够把 40+ 次无效拨号压成 1 次。
const masquePinFailWindow = 30 * time.Minute

// lastMasquePinFail 记最近一次「钉扎不匹配」的时刻（零值 = 没发生过）。
var lastMasquePinFail atomic.Value // time.Time

// rememberMasquePinFail 记下「刚刚撞到钉扎不匹配」。
func rememberMasquePinFail() {
	lastMasquePinFail.Store(time.Now())
}

// masquePinFailedAt 返回上次钉扎失败的时刻（零值 = 没发生过）。
func masquePinFailedAt() time.Time {
	v, _ := lastMasquePinFail.Load().(time.Time)
	return v
}

// masquePinBlocked 报告「现在该不该跳过 masque 系」。
//
// 纯函数（时间由参数传入），窗口边界直接决定「下次还试不试」，必须能单测。
func masquePinBlocked(now, failedAt time.Time) bool {
	if failedAt.IsZero() {
		return false
	}
	return now.Sub(failedAt) < masquePinFailWindow
}

// skipProtoNow 报告「本轮该不该跳过这个协议」，并给出跳过的原因。
//
// **只挡 masque-h2**（不是整个 masque 系）：钉扎失败确实来自 `cloudflareaccess.com`
// 那套 CONNECT-IP 证书，但证据只落在 h2 上 —— 真机 0.2.193 里 h3 的失败原因是
// `context canceled`（我们自己的预算到了），没有 x509 细节。宁可让 h3 继续试，
// 也不要因为 h2 的配置问题把一条可能能用的路一起封掉。
// wg/awg 不走这套证书，更不该被误伤。
func skipProtoNow(proto string, now, pinFailedAt time.Time) (bool, string) {
	if proto != protoMASQUEH2 {
		return false, ""
	}
	if masquePinBlocked(now, pinFailedAt) {
		return true, "MASQUE(h2) 证书钉扎与本机 config.json 不一致（换 IP 不会变好），先不再试它"
	}
	return false, ""
}

// abortOnNoNetwork 报告「这条错误是不是该让整条上游阶梯立刻收手」。
//
// 抽一层是为了让 dialFetchUnderlay 与 fetchVPNGateTextWithFallback 用同一个判据：
// 一处决定「不再换协议」，另一处决定「不再重建三次」。
func abortOnNoNetwork(msg string) bool {
	return noNetworkFailure(msg)
}

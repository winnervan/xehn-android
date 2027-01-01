package engine

import (
	"fmt"
	"net"
	"strings"
)

// 出口回退校验（0.2.164）。
//
// ## 为什么要有这一版
//
// 0.2.134 起，「查回来的出口 IP ≠ 节点 IP」就被当成「回退到 WARP/直连」，在
// Kotlin 侧直接熔断（断 VPN）。那条判据在下面这个真机案例里是对的：
//
//	节点 jp-118.240.250.95，出口 116.18.91.65 (CN) Chinanet   → 确实是回退
//
// 但它把**家宽节点的正常形态**也一起判死了。0.2.163 真机原文：
//
//	中继 kr-125.139.176.169-995 预热通过（第 3 个候选先到）
//	数据已通但出口 IP 125.139.176.170 与节点 125.139.176.169 不一致（疑似回退）
//	出口 IP 已补全：125.139.176.170 (KR) · Korea Telecom · AS4766 · 家宽
//	出口校验失败，已断熔：出口 IP 125.139.176.170 与节点 125.139.176.169 不一致
//	出口回退：为避免暴露真实出口，已断开连接；关闭系统 VPN
//
// 只差最后一位。VPN Gate 的家宽节点本来就是这样：OpenVPN server 地址和它真正
// 出网的地��经常是同一段里的相邻地址（运营商 NAT / 多出口 / 拨号池）。结果是
// 连上去 12~23 秒就被自己的熔断掐断，用户**完全不能用**，比慢严重一个量级。
//
// ## 现在的判据
//
// 只有能证明「出去的地址不属于这个节点所在的国家」时才判回退。逐条：
//
//	① 完全相等            → 正常
//	② 同一 /24            → 正常（家宽相邻地址，本版主修的那一条）
//	③ 双方国家都非空且不同 → **回退**（最硬的证据，0.2.134 那个案例走这条）
//	④ 出口国家 = 节点国家  → 正常（同国不同 IP：NAT / 多出口）
//	⑤ 拿不到国家信息      → 正常（无证据不误判）
//
// ⑤ 的方向是刻意选的：误断熔让用户完全不能用，漏报只是少一句提示。

// egressLeakFor 判断「出口 IP / 国家」是否证明这条链路回退了。
//
// 返回空串 = 正常（或没有证据）；非空 = 回退原因（上层据此熔断）。
// 纯函数，便于用例把每一档都钉住 —— 这段判据直接决定用户能不能上网。
//
// warp 是 Cloudflare trace 的 warp= 取值（"on" / "off" / "" 未知；0.2.245 起）。
// **只写进结论文案、不参与判定**：真机 0.2.244 有一次 14.241.241.129 (VN) 对
// 183.101.245.95 (KR) 被按「疑似回退到 WARP/直连」熔断，但日志里没有 warp=，
// 分不清是「真回退到前置 WARP」还是「中继出口与 GeoIP 库的国家不一致」。
// 两者下一刀完全不同（前者查中继没在转发，后者查 GeoIP 判定），所以必须带上。
func egressLeakFor(exitIP, exitCountry, nodeID, warp string) string {
	want := nodeIPFromID(nodeID)
	if want == "" || exitIP == "" {
		// 没有可比的对象：跳过校验，而不是拿一个错的预期去比对。
		return ""
	}
	if exitIP == want {
		return ""
	}
	// ② 同一 /24：家宽节点的常态。
	if sameIPv4Slash24(exitIP, want) {
		return ""
	}
	// ③ / ④：只能靠国家定夺。
	//
	// 要求两边都是 2 字母国家代码：三个数据源（Cloudflare trace 的 loc、ip-api 的
	// countryCode、ipinfo 的 country）给的都是代码，但只要有哪一天换成了全名
	// （"South Korea"），这里的 EqualFold 就会全部不等、把正常连接判成回退。
	// 格式不认识就当作「没有证据」，这是本文件第 ⑤ 条的同一原则。
	cc := nodeCountryFromID(nodeID)
	if cc == "" || len(strings.TrimSpace(exitCountry)) != 2 {
		return ""
	}
	if !strings.EqualFold(exitCountry, cc) {
		return fmt.Sprintf(
			"出口 IP %s (%s) 与节点 %s (%s) 不是同一个国家（%s）",
			exitIP, exitCountry, want, cc, warpVerdictText(warp))
	}
	// 同国不同段：运营商 NAT、多出口，属正常。
	return ""
}

// warpVerdictText 把 trace 的 warp= 翻译成「这段国家不符该怎么读」（0.2.245）。
//
//	warp=on   → 流量确实从 Cloudflare WARP 出去：真回退，中继没在转发
//	warp=off  → 流量没走 WARP：不是 WARP/直连回退，是国家判定（中继出口 / GeoIP）不一致
//	其它/空   → 没拿到证据，不下这个结论
func warpVerdictText(warp string) string {
	switch strings.ToLower(strings.TrimSpace(warp)) {
	case "on":
		return "warp=on：流量确实走了前置 WARP（真回退，中继没在转发）"
	case "off":
		return "warp=off：流量没走前置 WARP（不是 WARP/直连回退；国家不符来自中继出口或 GeoIP 判定）"
	default:
		return "warp=未取到：分不清是真回退还是中继 GeoIP 不一致"
	}
}

// sameIPv4Slash24 判断两个地址是否落在同一个 /24。
//
// 任一方不是合法 IPv4（IPv6、空、域名）就返回 false —— 宁可不认同一段，
// 也不要把 IPv6 前缀当成「相邻地址」放行。
func sameIPv4Slash24(a, b string) bool {
	ia := net.ParseIP(strings.TrimSpace(a)).To4()
	ib := net.ParseIP(strings.TrimSpace(b)).To4()
	if ia == nil || ib == nil {
		return false
	}
	return ia[0] == ib[0] && ia[1] == ib[1] && ia[2] == ib[2]
}

// nodeCountryFromID 从节点 id 里取国家代码（"kr-125.139.176.169-995" → "KR"）。
//
// 取不出来返回空串：调用方按「没有证据」处理，不做判断。
func nodeCountryFromID(id string) string {
	i := strings.IndexByte(id, '-')
	if i <= 0 {
		return ""
	}
	cc := strings.TrimSpace(id[:i])
	if len(cc) != 2 {
		return ""
	}
	return strings.ToUpper(cc)
}

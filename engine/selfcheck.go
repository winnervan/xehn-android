package engine

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/xhwarp/android-engine/warp"
)

// [selfcheck] —— 连上之后打**一行**结论，替代「用户贴 400 行日志」。
//
// 判据直接搬 docs/kb-index.md 的三条（那三条是 0.2.104–0.2.110 每一轮真机日志
// 反推出来的，之前只存在于文档里，靠人读日志套用）：
//
//	上游低 + 隧道低  → 端点抽奖 / 运营商限速：换节点才有用        verdict=upstream_low
//	上游高 + 隧道低  → 瓶颈在本机转发段（tun → 用户态 → netstack）：换节点永远白试
//	                                                            verdict=forward_slow
//	隧道高          → 这条链没问题：慢在服务端 / 单线程应用        verdict=ok
//
// 为什么值得单独做一个组件：0.2.107–0.2.110 的每次「慢」，流程都是
// 「让用户分享日志 → 我在 400 行里找 [diag] 两档 → 给出结论」，一轮一天。
// 压成一行之后，用户贴一行就够定位。
const (
	// selfcheckDelay 等隧道进入稳态：首包、DNS、TLS 慢启动都在这段时间里。
	// 太早量会量到慢启动（0.2.110 已经把「512 KB 短测 ≠ 稳态」写进坑表）。
	//
	// 0.2.182：8s → 15s（必读 §7 第 4 条，从 0.2.176 起一直被别的事挤掉）。
	// 真机 0.2.181 原文：连接 8.9s 成功，紧接着自检就在第 2 秒跑掉了 ——
	//
	//	[selfcheck] DNS 自诊跳过：1.1.1.1:443（字面 IP，不吃 DNS）此刻都不通，链路已停或没在转发
	//	[vpn] 测速流中断：Unable to resolve host "speed.cloudflare.com": No address associated with hostname
	//	[selfcheck] ep=8.6.112.173:2408 … egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
	//	[vpn] 出口实测速度 ≈1.9 MB/s（JP家宽40）
	//
	// 同一条连接，第 2 秒判「隧道不通」，第 30 秒量到 1.9 MB/s。15s 之后宿主栈的
	// DNS 才切进隧道，那时才有东西可测。
	selfcheckDelay = 15 * time.Second

	// selfcheckRetryDelay 是「首测没拿到数据、且原因是宿主栈 DNS 还没就绪」时
	// 等的那一拍（0.2.182）。不重测就会把「DNS 还没切过来」写成 tunnel_unreachable。
	selfcheckRetryDelay = 6 * time.Second

	// selfcheckGoodBps 是「够快」的地板：1 MB/s ≈ 8 Mbps。
	// 低于它的链路，浏览器体感已经是转圈；高于它就不再是「慢」的问题。
	selfcheckGoodBps = 1024 * 1024
)

// frontDeadShouldRecover 判断「前置端点判死」要不要触发一次自动重连（0.2.185）。
// 纯函数，便于用例钉住。
//
// 只在**已经连上的会话**里才算数：
//
//	connecting  本轮自己会换端点重来，再叠一次重连只会打乱时序
//	connected   用户正在用这条链路 —— 它其实不转发，必须重连
//
// 另外要求系统 VPN 真的起过：没起的时候「已连接」本身就是假的。
func frontDeadShouldRecover(state string, vpn bool) bool {
	return state == "connected" && vpn
}

// tunnelNeedsRemeasure 判断「这个隧道速度样本是不是低到该再量一次」（0.2.188）。
// 纯函数，便于用例钉住。
//
// 门槛是「够快地板的一半」。同一条链路的历史读数跨了 63 → 5311 KB/s，
// 单样本抽到最差几秒就会把好链路写成 forward_slow。
func tunnelNeedsRemeasure(bps int64) bool {
	return bps > 0 && bps < selfcheckGoodBps/2
}

// selfcheckRetryWorth 判断「首测没拿到数据」值不值得等一拍重测（0.2.182）。
// 纯函数，便于用例钉住。
//
// 只对**DNS 形状**的失败重测：刚刚连上时宿主栈的解析器还在切进隧道，
// `lookup proof.ovh.net: i/o timeout`、`No address associated with hostname`
// 都是「问不到名字」，不是「隧道不转发」。
//
// 反过来 `dial tcp 1.1.1.1:443: i/o timeout`（字面 IP 拨不通）**不重测** ——
// 那是隧道真没转发，再等一拍只会把正确的结论推后 18 秒。
//
// **0.2.205 补一类：`通路停住` 也算值得重测。**
//
// 真机 0.2.204 里两轮都报「预热后没有新数据」，而同一时刻经 mixed-port 量到的
// 出口速度是 112 KB/s 与 **2616 KB/s** —— 后者显然不该判成「隧道不转发」。
// 那种情形的特征是「连接都建立好了、流全活着，就是没有新字节」，属于链路瞬时
// 停住（双跳 TCP-in-TCP 遇上丢包时很常见），等一拍多半能恢复。
// 与「对端把连接关了」区分开：后者是探测目标的问题，重测没有意义。
func selfcheckRetryWorth(why string) bool {
	if why == "" {
		return false
	}
	for _, m := range []string{
		"通路停住",
		"宿主栈解析域名超时",
		"lookup ",
		"no such host",
		// 真机 0.2.181 原文（同一份日志里出现了 6 次）：
		//   [vpn] 测速流中断：Unable to resolve host "speed.cloudflare.com":
		//         No address associated with hostname
		"No address associated with",
		// **「测速被取消」不是连通性的结论**（0.2.219）。
		//
		// 真机 0.2.218（2026-12-17 20:0x）第四轮：
		//
		//	[engine] 出口测速（经 mixed-port）≈194 KB/s
		//	[selfcheck] 隧道测速失败原因：proof.ovh.net → 测速被取消
		//	[selfcheck] … egress=194KB/s tunnel=n/a verdict=tunnel_unreachable
		//
		// 「被取消」只说明这次测速没跑完（调用方 deadline / 会话收尾），
		// 与「隧道不转发」是两件事。直接判 tunnel_unreachable 会让用户去查一条
		// 根本没坏的路 —— 和 0.2.204「引擎自己取消的量速不许记失败记忆」同一个病。
		"测速被取消",
		"被取消",
		// **目标侧/传输阶段失败**（0.2.224）。真机 0.2.223 RU 轮：
		//
		//	[engine] 出口测速（经 mixed-port …）没拿到数据：…状態: HTTP 429
		//	[selfcheck] 隧道测速失败原因：proof.ovh.net → TLS context deadline exceeded
		//	[selfcheck] … egress=567KB/s tunnel=n/a verdict=tunnel_unreachable
		//
		// 同一时刻 mihomo 明明有 `[TCP] 198.18.0.1:57400 --> proof.ovh.net:443
		// match Match using 订阅出口[openvpn-exit]` —— tun 已经交给内核了。
		// TLS 握手超时 / HTTP 429 / 首字节超时 / 响应阶段失败，都是「这次没测成」，
		// 不是「隧道不转发」，值得等一拍重测再下判据。
		"TLS",
		"首字节超时",
		"状态: HTTP",
		"HTTP 429",
		"连接:",
		"请求:",
		"响应:",
	} {
		if strings.Contains(why, m) {
			return true
		}
	}
	return false
}

// tunnelProbeTargetSideFailure 报告隧道测速失败原因是否属于「测速目标/传输阶段」
// 而不是「隧道不转发」（0.2.224）。
//
// 命中这些阶段说明测量还没走到「读数据」就失败了：拨号/连接、TLS 握手、发请求、
// 读响应、首字节超时、HTTP 非 200（例如 Cloudflare 429）。这些都不能作为
// 「tun 没把包交给内核」的证据 —— 同一时刻 mihomo 的 [TCP] 匹配日志可能明明在。
func tunnelProbeTargetSideFailure(why string) bool {
	if why == "" {
		return false
	}
	for _, m := range []string{
		"TLS",
		"首字节超时",
		"状态: HTTP",
		"HTTP 429",
		"连接:",
		"请求:",
		"响应:",
	} {
		if strings.Contains(why, m) {
			return true
		}
	}
	return false
}

// selfcheckVerdict 把数字压成一个结论 + 一句人话。
// 纯函数，方便单测（selfcheck_test.go）。
//
// egressBps > 0 表示这条会话叠了第二跳出口，并且出口自己量到过速度。那时
// 「上游」这个基线必须换成出口节点自身 —— 0.2.121 真机：
//
//	[selfcheck] upstream=10361KB/s tunnel=249KB/s verdict=forward_slow
//	[vpn] 出口实测速度 ≈263 KB/s（JP家宽01）
//
// 10 MB/s 是 WARP 前置，隧道里走的是「WARP → JP 节点」，那节点只有 263 KB/s。
// 结论原本写成「本机转发慢、换节点无效」，正好说反了。
//
// **出口和隧道都低于地板时不许判 forward_slow**（0.2.222）。
//
// 真机 0.2.221：egress=634KB/s、tunnel=172KB/s，两者都低于 1 MB/s 的地板，
// 却是**两次不同口径的测量**（出口 800ms 预热 + 2s 采样，隧道 600ms + 1.2s），
// 中间还隔着十几秒。这种读数只能说「这条链此刻就是慢」，分不出慢在节点还是
// 慢在转发段 —— 判成 forward_slow 会让用户去换一台根本换不动的机器。
// 以前 `default` 分支不检查 egress 是否够快，就是这个误判的来源。
func selfcheckVerdict(upstreamBps, tunnelBps, egressBps int64, tunnelWhy string, egressFailed, routeMatched bool) (verdict, hint string) {
	if tunnelBps <= 0 {
		// 隧道测不出数据只有两种可能：隧道没在转发，或测速端点本身被墙。
		// 两种都不是「速度」问题，所以不套上面那三条判据。
		//
		// **但出口自己刚量到过速度时，第二种可能已经被排除**（0.2.200）。
		//
		// 真机 0.2.199（2026-12-15 14:0x）三轮里后两轮就是这样：
		//
		//	[engine] 出口测速（经 mixed-port 127.0.0.1:33725）≈1053 KB/s
		//	[selfcheck] ep=8.6.112.222:2408 … egress=1053KB/s tunnel=n/a
		//	            verdict=tunnel_unreachable
		//
		// 同一个内核、同一条出口，mixed-port 能跑 1053 KB/s，说明端点完全可达；
		// 而这一轮 mihomo 的 [TCP] 日志里 tun 侧（198.18.0.1）**一条连接都没有**，
		// mixed-port 侧有 13 条 —— 包根本没从 tun 交到内核手里。
		// 这时若还写「测速端点被墙」，排查方向就整个跑偏（我上一轮就被这句带偏过）。
		//
		// **0.2.224：目标侧失败 / 路由已匹配 / 本轮出口没样本，都不能断言「tun 没交包」。**
		//
		// 真机 0.2.223 RU 轮：出口测速 HTTP 429、隧道测速 proof.ovh.net TLS 超时，
		// 但 mihomo 里 `[TCP] 198.18.0.1:57400 --> proof.ovh.net:443 match Match
		// using 订阅出口[openvpn-exit]` 明明在 —— tun 已经交给内核了。旧判据只看
		// 「egress>0 且 tunnel<=0」，把一次目标侧失败写成了「tun 没接管」。
		targetSide := tunnelProbeTargetSideFailure(tunnelWhy)
		if targetSide || routeMatched {
			why := "测速目标本轮不可达/被限流"
			if targetSide && tunnelWhy != "" {
				why += "（" + tunnelWhy + "）"
			}
			if routeMatched {
				why += "；mihomo 已记录该目标的 [TCP] 匹配（tun→内核已交给出口），失败在出口/目标侧"
			}
			return "tunnel_unreachable",
				"系统隧道测不出数据：" + why + "，不能据此判定 tun 未接管"
		}
		if egressFailed {
			// 本轮出口测速没有样本：快照里的 EgressBps 可能是上一轮的旧值，
			// 不能再拿它当「出口本身已证通」的证据。
			return "tunnel_unreachable",
				"系统隧道测不出数据；本轮出口测速也没有拿到样本，不能据此判定 tun 未接管" +
					"（先看连通性 / 测速端点，再查 tun）"
		}
		if egressBps > 0 {
			return "tunnel_unreachable",
				fmt.Sprintf("出口本身是通的（本次经 mixed-port 量到 %s），但系统 tun 没把包交给内核："+
					"不是测速端点被墙，也不是速度问题 —— 查 tun 是否被内核真正接管"+
					"（重启内核 / 换前置端点之后最可疑）", kbPerSec(egressBps))
		}
		if tunnelWhy != "" {
			return "tunnel_unreachable",
				fmt.Sprintf("系统隧道测不出数据（%s）：先看连通性（测速端点被墙 / 隧道没转发），不是速度问题", tunnelWhy)
		}
		return "tunnel_unreachable",
			"系统隧道测不出数据：先看连通性（测速端点被墙 / 隧道没转发），不是速度问题"
	}
	slow := tunnelBps < selfcheckGoodBps
	// 叠了第二跳时，先跟出口节点自己比。
	if egressBps > 0 {
		switch {
		case !slow:
			return "ok", "这条链够快；若应用仍慢，看服务端或单线程应用"
		case tunnelBps*3 >= egressBps*2:
			// 隧道跑到了出口能力的 2/3 以上：这就是出口节点的上限。
			return "egress_limited",
				"瓶颈在出口节点本身：隧道速度≈该节点自测速度，换国家/换节点才有用"
		case egressBps < selfcheckGoodBps:
			// 两个数都低于地板：谁也别怪。hint 里绝不能出现「出口自测够快」——
			// 那正是这一档被误判时写错的那句话。
			return "both_low",
				"出口和隧道都低，分不清是节点波动还是转发，先同口径复测"
		default:
			return "forward_slow",
				"出口节点自测够快而隧道慢：瓶颈在本机转发段，换节点无效"
		}
	}
	switch {
	case !slow:
		return "ok", "这条链够快；若应用仍慢，看服务端或单线程应用"
	case upstreamBps >= selfcheckGoodBps:
		return "forward_slow",
			"上游够快而隧道慢：瓶颈在本机转发段，换节点无效"
	case upstreamBps > 0:
		return "upstream_low",
			"上游本身慢：端点抽奖或运营商限速，换节点 / 等下一轮择优"
	default:
		return "tunnel_slow_no_baseline",
			"隧道慢且没有上游基线（订阅或直连节点）：先补一次上游测速再判断"
	}
}

// kbPerSec 把 B/s 写成 KB/s，0 与负值统一写 n/a —— 日志里「0KB/s」会被误读成
// 「测了，是 0」，而事实是「没测出来」。
func kbPerSec(bps int64) string {
	if bps <= 0 {
		return "n/a"
	}
	return fmt.Sprintf("%dKB/s", bps/1024)
}

// runSelfcheck 在独立 goroutine 里量一次「用户真正在用的那条路」（系统 tun），
// 结合端点池里的上游实测，打一行带结论的日志。
//
// 不能用 Connect 里那个 ctx：那个 goroutine 一返回就 cancel（见 engine.go 的
// `defer cancel()`），自检还没睡醒就被取消。这里用 Background + 状态复核。
func (e *Engine) runSelfcheck(endpoint, proto string) {
	defer func() {
		if r := recover(); r != nil {
			e.sess.logf("[selfcheck] 内部错误（已拦住，没让它穿过 JNI）: %v", r)
		}
	}()
	if endpoint == "" {
		return
	}
	sessionGen := e.sess.connGeneration()
	time.Sleep(selfcheckDelay)
	if !e.selfcheckStillOn(endpoint, sessionGen) {
		return
	}
	// 本进程的 socket 真的被路由进 tun 吗？不检查就会测出**直连速度**。
	//
	// 真机 2026-12-11：订阅/出口模式下 App 会把自身排除出 VPN，此时
	// measureSystemTunnelBps 用不含 protect 的 net.Dialer 直连出去，量到
	// 17.8 MB/s（本机宽带），却被当成隧道速度，结论还写成 verdict=ok。
	// 这种「假 OK」比不测更危险 —— 用户会以为链路没问题。
	if !warp.HostStackProbeInTunnel() {
		e.sess.logf("[selfcheck] 跳过：本进程的 socket 不在隧道内（排除自身），" +
			"此时量到的是直连速度，不能当隧道吞吐")
		return
	}
	// DNS 自诊放在测速**之前**（0.2.176）：它只要 2.5 秒（三台并发），而且
	// 测速那 12 秒里最容易挂的就是 DNS —— 先问一遍，测速失败时旁边就已经有
	// 答案了，不用再等一轮真机。
	e.logDNSDiagnosis()
	// 探测窗口起点：用来核对窗口内 mihomo 是否把测速目标从 tun 交给出口（0.2.224）。
	probeStarted := time.Now()
	tunnelBps, tunnelWhy := warp.ProbeSystemTunnelBpsWithReason(context.Background(), 4)
	// 首测拿到「可恢复」形状的失败时不下判据，等一拍再量（0.2.182 / 0.2.205）。
	//
	// 文案**必须把原因原文带上**（0.2.205）：以前的写法把原因写死成
	// 「宿主栈 DNS 还没切进隧道」，而 0.2.205 起「通路停住」也会走到这里，
	// 那时这句话就是错的 —— 排查时会顺着 DNS 方向白找。
	if tunnelBps <= 0 && selfcheckRetryWorth(tunnelWhy) {
		e.sess.logf(
			"[selfcheck] 首测没拿到数据（%s）：%d 秒后重测一次，本轮先不下判据",
			tunnelWhy, int(selfcheckRetryDelay/time.Second))
		time.Sleep(selfcheckRetryDelay)
		if !e.selfcheckStillOn(endpoint, sessionGen) {
			return
		}
		tunnelBps, tunnelWhy = warp.ProbeSystemTunnelBpsWithReason(context.Background(), 4)
	}
	// 量到一个偏低的数字时，再量一次取较大值（0.2.188）。
	//
	// 同一条链路的历史读数：63 / 300 / 439 / 1365 / 3060 / 3315 / 5311 KB/s。
	// 单样本 + 4 条流很容易抽到「最差的那几秒」，然后把一条好链路写成
	// `forward_slow`（判据本身没错，是样本错了）。多花一次十几秒，换掉一半误报。
	if tunnelNeedsRemeasure(tunnelBps) {
		e.sess.logf("[selfcheck] 隧道测到 %s（低于 %s 的一半）：再量一次取较大值，避免单样本误判",
			kbPerSec(tunnelBps), kbPerSec(selfcheckGoodBps))
		if bps2, _ := warp.ProbeSystemTunnelBpsWithReason(context.Background(), 4); bps2 > tunnelBps {
			tunnelBps = bps2
		}
	}
	if tunnelBps <= 0 && tunnelWhy != "" {
		// 带上原因：`tunnel=n/a` 本身分不出「DNS 挂 / IP 不通 / TLS 被拦 / 真没转发」，
		// 而这四种的下一刀完全不同（0.2.171 真机两轮 n/a 就是这么白丢的）。
		e.sess.logf("[selfcheck] 隧道测速失败原因：%s", tunnelWhy)
	}
	// 探测本身要十几秒，期间用户可能已经断开或换了节点：结论必须挂在**当前**会话上，
	// 否则会把上一轮的慢摊到新连接头上。
	if !e.selfcheckStillOn(endpoint, sessionGen) {
		return
	}
	var upstreamBps int64
	if wb := e.warpBackendOf(); wb != nil {
		upstreamBps = wb.verifiedBpsFor(proto, endpoint)
	}
	// 出口自己量到的速度（Kotlin 侧回传）：有它就用它当基线，见 selfcheckVerdict。
	snap := e.sess.snapshot()
	egressBps, egressKind := snap.EgressBps, snap.Egress
	// 判据马上就要用出口这个数，而它可能是十几秒前用**另一个窗口**量的（0.2.222）。
	//
	// 隧道这一次刚量完，现在紧接它再量一次出口：两边都用 800ms 预热 + 2s 采样，
	// 中间不夹睡眠，这才是「同口径背靠背」。量不到就回退回传基线，但把
	// 「那个数是多久以前量的」写进日志 —— 读者得能看出两个数不同时刻。
	egressNote := ""
	if tunnelBps > 0 && tunnelBps < selfcheckGoodBps && egressKind != "" {
		if !e.selfcheckStillOn(endpoint, sessionGen) {
			return
		}
		if bps, note := e.remeasureEgressBackToBack(); bps > 0 {
			egressBps, egressNote = bps, note
		} else {
			egressNote = fmt.Sprintf("%s；改用 App 回传基线 %s（实测于 %s 前，与隧道测速不同窗口）",
				note, kbPerSec(egressBps), e.sess.egressAge().Round(time.Second))
		}
		e.sess.logf("[selfcheck] 出口复测：%s", egressNote)
	}
	// 探测窗口内 mihomo 有没有「tun 侧（198.18.0.1）→ 测速目标」的 [TCP] 匹配：
	// 有就证明 tun 已经把包交给内核并命中出口（0.2.224）。
	routeMatched := false
	if tunnelBps <= 0 {
		if wb := e.warpBackendOf(); wb != nil {
			routeMatched = wb.tcpMatchedSince(warp.SystemTunnelProbeHosts(), probeStarted)
		}
	}
	egressFailed := e.sess.egressProbeFailedNow()
	verdict, hint := selfcheckVerdict(upstreamBps, tunnelBps, egressBps, tunnelWhy, egressFailed, routeMatched)
	// 同一份结论写两处：日志给人看过程，快照给界面看结果（首页那颗胶囊）。
	//
	// 有出口时打印**出口**的速度而不是上游：真机日志里出现过
	// `upstream=n/a tunnel=534KB/s`，读的人根本不知道 534 是「走完 JP 节点之后」
	// 的速度，而 JP 节点自己只有 284 KB/s —— 那才是这条链的瓶颈。
	e.sess.setSelfcheck(verdict, hint, upstreamBps/1024, tunnelBps/1024, egressBps/1024, egressKind)
	switch {
	case egressBps > 0:
		e.sess.logf("[selfcheck] ep=%s proto=%s egress=%s tunnel=%s verdict=%s hint=%s",
			endpoint, proto, kbPerSec(egressBps), kbPerSec(tunnelBps), verdict, hint)
	case egressKind != "":
		// Psiphon / 订阅出口不测速度：写清「走的是哪种出口、没量」，别打 upstream=n/a。
		e.sess.logf("[selfcheck] ep=%s proto=%s egress=%s(未测速) tunnel=%s verdict=%s hint=%s",
			endpoint, proto, egressKind, kbPerSec(tunnelBps), verdict, hint)
	default:
		e.sess.logf("[selfcheck] ep=%s proto=%s upstream=%s tunnel=%s verdict=%s hint=%s",
			endpoint, proto, kbPerSec(upstreamBps), kbPerSec(tunnelBps), verdict, hint)
	}
}

// remeasureEgressBackToBack 紧接隧道测速之后再量一次出口，**窗口与隧道一致**。
//
// 0.2.222：判据用到的两个数必须同口径。隧道那一次走
// warp.systemTunnelBpsVia，出口这一次走 warp.MeasureViaLocalSocks ——
// 后者是**不带 Tuned 的通用版**，两边都用 800ms 预热 + 2s 采样。
// 这里刻意不用 MeasureViaLocalSocksTuned：窗口写死在调用点时，
// 将来谁调了 speedProbeWarmup/Window，这两条路就会悄悄分叉，
// 而误判正是这么来的。
//
// 返回 (0, 原因) 表示这次没量到，调用方回退到 App 回传的基线。
func (e *Engine) remeasureEgressBackToBack() (int64, string) {
	wb := e.warpBackendOf()
	if wb == nil {
		return 0, "没有隧道会话，量不了出口"
	}
	addr, kind := egressSpeedProxyAddr(wb.nativeEgressMixedPort(), wb.SocksAddr())
	if addr == "" {
		return 0, "mixed-port 与会话 SOCKS 都还没起来，量不了出口"
	}
	// 预算给够：预热 + 采样 2.8s，再加 4 条流的建连余量。
	bps, why := warp.MeasureViaLocalSocks(context.Background(), addr, 4, 12*time.Second)
	if bps <= 0 {
		return 0, fmt.Sprintf("经 %s %s 没拿到数据（%s）", kind, addr, why)
	}
	return bps, fmt.Sprintf("经 %s %s 同窗口复测 %s（预热/采样与隧道测速一致）",
		kind, addr, kbPerSec(bps))
}

// logDNSDiagnosis 打一行 DNS 自诊 + 一行判读（0.2.176）。
//
// 为什么单独做一件事而不是继续加后缀：0.2.171/0.2.172 把「DNS 超时」这个词补进了
// 失败原因，可**为什么超时**始终没有证据 —— 唯一能回答这个问题的行
//
//	[mihomo] [UDP] 198.18.0.1:13836 --> 198.18.0.2:53 match Match using 订阅出口
//
// 是 mihomo 明细，被 VpnLog 的「已省略 N 行 mihomo 明细（DNS/规则/超时连接）」
// 过滤掉了。0.2.175 就是在「判据看不见」的状态下发版、再等一轮真机的。
// 这里自己发查询（普通 UDP，**故意不 protect**），走免限流的 `[selfcheck]` 通道。
//
// 问三台是为了分开三条路：
//
//	198.18.0.2:53  tun 网内地址 —— 真机 0.2.174 抓到宿主栈就打这里（0.2.175 才加进 hijack）
//	1.1.1.1:53     下发给应用的第一个 DNS
//	8.8.8.8:53     下发给应用的第二个
//
// 再加一项 HostStackResolve（Go 自己的解析器 → Android getaddrinfo → netd）：
// 它和 198.18.0.2 那一项本该给同一个答案，不一致就说明宿主栈没走 tun DNS。
func (e *Engine) logDNSDiagnosis() {
	defer func() {
		// 自检整体已经有 recover；这里再包一层，因为 DNS 自诊是本版新代码。
		if r := recover(); r != nil {
			e.sess.logf("[selfcheck] DNS 自诊内部错误（已拦住）：%v", r)
		}
	}()
	// **先确认链路还活着**（0.2.177）。真机 0.2.176 的原文：
	//
	//	[tunnel] [mihomo] Closing outdated proxy [openvpn-exit] / Device closed …
	//	[selfcheck] DNS 自诊 查询 speed.cloudflare.com：198.18.0.2:53→无应答（超时） · … · 宿主栈→超时
	//	[selfcheck] DNS 自诊判读：hijack 没接住 tun 网内 DNS（198.18.0.2:53 无应答）…
	//
	// 那一刻用户刚点了断开、mihomo 已经关了 —— 三条查询当然全超时。于是判读
	// 把一个**已经不存在的前提**写成了结论，比不判更坏：下一版会去改 hijack。
	// 字面 IP 不吃 DNS，先用它问一句「隧道还在不在」。
	if !hostStackReachableInTunnel(selfcheckLivenessAddr, selfcheckLivenessTimeout) {
		e.sess.logf("[selfcheck] DNS 自诊跳过：%s（字面 IP，不吃 DNS）此刻都不通，链路已停或没在转发 —— "+
			"这时任何 DNS 查询都会超时，不能当 hijack 的结论", selfcheckLivenessAddr)
		return
	}
	servers := []string{"198.18.0.2:53", "1.1.1.1:53", "8.8.8.8:53"}
	probes := warp.ProbeDNSServers(context.Background(), servers,
		warp.DNSProbeName, 2500*time.Millisecond)
	hostIPs, hostWhy := warp.HostStackResolve(context.Background(),
		warp.DNSProbeName, 4*time.Second)
	e.sess.logf("[selfcheck] DNS 自诊 %s",
		warp.FormatDNSDiagnosis(probes, warp.DNSProbeName, hostIPs, hostWhy))
	e.sess.logf("[selfcheck] DNS 自诊判读：%s",
		warp.DNSDiagnosisVerdict(probes, hostIPs, hostWhy))
}

// selfcheckLivenessAddr / selfcheckLivenessTimeout 是 DNS 自诊的前置问句（0.2.177）。
//
// 用字面 IP（1.1.1.1:443，真机日志里一行接一行全通的那个）而不是域名：
// 要问的是「隧道还在不在」，问域名等于把要诊断的东西当成前提。
const (
	selfcheckLivenessAddr    = "1.1.1.1:443"
	selfcheckLivenessTimeout = 2500 * time.Millisecond
)

// hostStackReachableInTunnel 用宿主栈（不 protect）拨一次字面 IP，判断隧道是否还在转发。
//
// 只建连不读字节：TCP 三次握手回来就说明「本进程 → 系统 tun → 内核 → 出口」
// 这条路此刻是通的，够用来决定「要不要下 DNS 的结论」。
func hostStackReachableInTunnel(addr string, timeout time.Duration) bool {
	c, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// selfcheckStillOn 判断这次自检还该不该出结论：会话仍连着、端点没换，且
// 仍然是同一个已连接会话（connGen 未变，0.2.227）。
func (e *Engine) selfcheckStillOn(endpoint string, sessionGen uint64) bool {
	s := e.sess.snapshot()
	return s.State == StateConnected && s.Endpoint == endpoint &&
		e.sess.connGeneration() == sessionGen
}

// connGeneration 返回当前「已连接会话」的代数（0.2.227）。
func (s *session) connGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connGen
}

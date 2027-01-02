package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/xhwarp/android-engine/subout"
)

// frontWatch 盯「WARP 前置那条 wireguard 出站」在这一次连接里的健康度（0.2.159）。
//
// 为什么需要它：真机日志里最贵的故障是「前置握手成功、之后 keepalive 有去无回、
// 每 15 秒重握手一次、三个中继各自烧满 32 秒预热窗口一起判死」。这条链路上，
// 内核（warp-base 出站）和我们的出口（openvpn）都在同一个进程里，日志却只有内核
// 单方面自报 —— 用户看到的只是「连不上」，我们看不到「到底哪一段断了」。
//
// 这里补两样东西，都是**只读旁证**，不参与决策：
//
//	① 内核自己说的话：`stopped hearing back after 15 seconds`、
//	   `Handshake did not complete after 5 seconds` —— 命中就计数；
//	② 主动心跳：每 10 秒拿内核自己的 REST 接口敲一次 warp-base
//	   （/proxies/warp-base/delay 到字面 IP），把「此刻前置能不能转发字节」记下来。
//
// 有了这两条，下一份真机日志就能回答 0.2.158 之后仍未确认的问题：
// 三个中继 Timeout 的那一刻，前置**已经死了**（心跳也失败、且内核在重握手），
// 还是**前置活着、坏的是出口**（心跳通、内核没重握手）。两种情况的下一刀完全不同。
const (
	frontHeartbeatEvery  = 10 * time.Second
	frontHeartbeatBudget = 120 * time.Second
	// 毫秒，单次前置心跳探测的预算。0.2.250：2500 → 2000（与就绪/合并窗 2500ms
	// 一起做折中，把「死轮」成本从 ~5.7s 压回 ~4.5s）。它要过的是一次普通 /delay，
	// 健康样本 160–250ms，2000ms 仍有余量。
	frontHeartbeatTimeout = 2000

	// frontProbeNowTimeout 是 probeNow（交接探测里那次主动心跳）**自己的**预算（0.2.244）。
	//
	// 原来它没有独立预算，直接拿整轮 ctx 去调，探测自带的 2500ms 预算叠在
	// 已经耗掉一大半的合并窗上：真机 #3 的「等待 2001ms + 探测 1 次」整段 3075ms
	// 里，那次心跳什么时候开始、走了多久，日志里一个字都没有 —— 因为超时是被
	// 整轮 ctx 掐的，返回值是 Unknown，连耗时都没人记。
	// 给它一条独立的预算：判据只看这条 ctx，耗时也能如实带出来。
	//
	// **0.2.244 回归修复（真机）**：初版给 1500ms，被 ProbeProxyDelayContext 的
	// 「留 100ms 余量」裁成 1400ms，内核的 /delay 在 1400–1412ms 回 504 → 被当成
	// frontProbeDead，11 次心跳全判死并摘端点，成功率 5/5 → 3/5。
	// 而熬过 690–733ms 的 3 次（实测 /delay 174/204/169ms）都连上了，说明前置
	// 此时只是**慢**（冷启握手 ~1.5–1.7s），不是死。
	// 预算必须比探测自己的 frontHeartbeatTimeout 多留出余量（0.2.250：2000+200 →
	// 2200ms），才能保证那次探测不被裁短 —— 否则「没测出延迟」测的是我们的耐心，
	// 不是前置。
	frontProbeNowTimeout = 2200 // 毫秒

	// frontLaggyMs 是「前置在抖」的延迟门槛（0.2.169）。
	//
	// 真机 0.2.168 同一轮里出现了两组对照：
	//
	//	失败轮  [front] 前置心跳 1：893 ms（内核自报重握手 1 次）
	//	        中继 jp-39.111.147.54-1195 未能起来（20s 内没能开始转发: Timeout → https://8.8.8.8/）
	//	成功轮  [front] 前置心跳 1：170 ms
	//	        中继 jp-39.111.147.54-1195 预热通过（第 2 个候选先到）
	//
	// **同一个中继**：在前置 893ms 的那一轮被判死，在前置 170ms 的那一轮顺利通过。
	// 也就是说那三个「同时全灭」不是节点的结论，是**前置在抖时 20s 窗口不够用**。
	//
	// 健康前置的心跳稳定在 160–180ms（本文件与 §5 的多轮真机都是这个量级）。
	// 500ms 留了近三倍余量：低于它只能是链路本身慢，不该拿来解释中继超时。
	frontLaggyMs = 500

	// frontSpikeMs 是「单次心跳高延迟」独立判据的门槛（0.2.226）。
	//
	// 真机一次心跳 1266ms、三条 OpenVPN 中继 11s/20s 全无握手，而 slowStreak
	// 只有 1（旧判据要求连续 2 次）→ 整轮被当成节点的结论、白耗一次名额。
	// 这条判据只在「≥1000ms」**且本轮中继全无 handshake complete** 时成立；
	// 不改原来的 500ms×连续 2 与 rawFlaps 门限。
	frontSpikeMs = 1000
)

// frontFlapMarkers 是内核自报「这条 wireguard 会话**确实**断了」的原话。
//
// 0.2.179 起只留一句：`Handshake did not complete after 5 seconds` —— 它表示
// 握手**没完成**，会话确实不成立。
//
// 删掉的另一句是本文件原来的第二项：
//
//	[WG](warp-base) peer(…) - Retrying handshake because we stopped hearing back after 15 seconds
//
// §6 第 1 条早就把它判成**正常空闲行为**（45 秒窗口里探针 10/10 全绿时它照样出现；
// keepalive 不引发回包，15s 计时器看的是「有没有收到任何入站包」）。可 frontFlapMarkers
// 一直把它算成「会话断了」，于是 frontFlapFlood 数到 6 就把一条**健康**端点摘掉。
//
// 真机 0.2.178 的原文（同一轮里心跳一直通、链路一直在传字节）：
//
//	[front] 前置心跳 1：239 ms / 心跳 2：173 ms
//	[mihomo] [WG](warp-base) peer(…) - Retrying handshake because we stopped hearing back after 15 seconds
//	[selfcheck] ep=8.6.112.219:2408 … tunnel=336KB/s            ← 这条链路是好的
//
// 0.2.177 更直接：`心跳 5/6 通（最长连续失败 1 次）` 的同时
// `前置重握手 6 次（阈值 6）：这条会话已失效，摘掉端点 8.6.112.231:2408`。
// 也就是说：**一边说链路通，一边把它扔进垃圾桶。**
//
// 0.2.180 再收紧一档：这一句只表示「**这一次** initiation 没在 5 秒内被应答」，
// 而 awg 的垃圾包/i1 会把应答推后。所以它只记账，**等后续应答来销账**——
// 之后收到 `Received handshake response` / `transport packet lined up` 就退回
// （见 frontHealMarkers 与 observe）。真断的会话没有人销账，阈值照旧会到。
var frontFlapMarkers = []string{
	"Handshake did not complete after",
}

// frontIdleMarkers 是「内核在重试，但这是已知的正常空闲行为」的原话（0.2.179）。
//
// 只打一行提示、**不计数**：它出现的频率完全取决于空闲时长，不是健康度指标。
var frontIdleMarkers = []string{
	"Retrying handshake because we stopped hearing back",
}

// frontHealMarkers 是「这只 peer 其实又握上了、而且链路在过字节」的原话（0.2.180）。
//
// 为什么单靠 `Handshake did not complete after` 还不够：0.2.179 真机同一轮里，
// 它在**数据面已经通了**的情况下照样出现，紧接着下一行就是握手应答：
//
//	[tunnel] 前置就绪（warp-base 可过数据，1s）
//	[tunnel] 前置交接后数据面已通：167 ms（第 1/3 次）      ← 这条链路是好的
//	[tunnel] [front] 内核自报前置重握手（第 4 次）：… Handshake did not complete after 5 seconds, retrying (try 3)
//	[tunnel] [mihomo] [WG](warp-base) peer(…) - Received handshake response   ← 同一秒就握上了
//	[tunnel] [front] 内核自报前置重握手（第 5 次）：… retrying (try 4)
//	[tunnel] [front] 前置小结：心跳 0/0 通（最长连续失败 0 次），内核自报重握手 5 次
//
// 而那一轮 `[selfcheck] … egress=775KB/s tunnel=802KB/s`。
//
// 机制：awg 的 `jc/jmin/jmax` 垃圾包与 `i1` 会把握手应答推后，wireguard 那个 5 秒
// 定时器会在**应答到达之前**到期；到期后它会再发一次 initiation 并打印这句话 ——
// 也就是「这一次尝试超时」，不是「这条会话断了」。判据必须等「之后有没有应答」。
var frontHealMarkers = []string{
	"Received handshake response",
	"transport packet lined up with another msg type",
}

// frontFlapFlood 是「前置这条会话已经不能用了」的重握手次数阈值（0.2.167）。
//
// 真机 0.2.166 第 3 轮：`内核自报前置重握手` 一路数到 **22 次**，中间夹着
// 连续 `Handshake did not complete after 5 seconds, retrying (try 2…19)` ——
// 也就是 wireguard 一直在握不上手。可 `fw` 心跳那几次偏偏是通的（170ms），
// 于是这条端点既没被判死、也没被遗忘，下一次连接又从缓存里排到最前。
//
// 6 次取值依据：健康轮次里 flaps 是 0–1 次（`Retrying handshake because we
// stopped hearing back` 是已知的正常空闲行为，见 §6）。6 次意味着至少三个
// 完整的 5s/15s 周期都没握上，那时候会话已经不是「抖」而是「坏」。
//
// 刻意**不做**的事：不在超标时断开重连 —— 用户可能正靠那点残余流量在用；
// 只把这条端点从「已验证」池里摘掉，下一轮换一个。
const frontFlapFlood = 6

// frontFlapVerdict 判断这条前置会话是不是已经坏到该从缓存里摘掉。
// 参数必须是 rawFlaps（自愈不回减的会话累计重握手）。
// 纯函数，便于用例把阈值钉住。
func frontFlapVerdict(rawFlaps int) bool {
	return rawFlaps >= frontFlapFlood
}

// frontFlapLine 报告这一行内核日志是否代表「前置会话断了」。纯函数，便于用例钉住。
func frontFlapLine(line string) bool {
	for _, m := range frontFlapMarkers {
		if strings.Contains(line, m) {
			return true
		}
	}
	return false
}

// frontIdleLine 判断这一行是不是「已知的正常空闲重握手」（0.2.179）。
//
// 判成它就有两个后果：不计入 flaps、不触发摘端点。
func frontIdleLine(line string) bool {
	for _, m := range frontIdleMarkers {
		if strings.Contains(line, m) {
			return true
		}
	}
	return false
}

// frontHealLine 判断这一行是不是「其实又握上了 / 链路在过字节」的证据（0.2.180）。
//
// 它不是「断线判据」，而是**撤回**上一次断线判据的依据：命中它就把还没被应答的
// 那一次重握手计数退回（见 observe）。
func frontHealLine(line string) bool {
	for _, m := range frontHealMarkers {
		if strings.Contains(line, m) {
			return true
		}
	}
	return false
}

// frontWatch 汇总前置的两类旁证。
type frontWatch struct {
	report func(string)

	mu       sync.Mutex
	flaps    int // 已销账口径：自愈时可回退，供探测/诊断使用
	rawFlaps int // 自愈不回减的会话累计重握手；用于 flood 阈值与摘端点
	ok       int // 心跳探测成功次数
	fail     int // 心跳探测失败次数
	streak   int // 当前连续失败次数
	worst    int // 连续失败的最大值
	rounds   int // 心跳轮次
	// slowStreak 是最近连续「慢成功或失败」的次数（0.2.2xx）。
	//
	// 0.2.169 拿整轮最大延迟 maxMs 一票定终身：第 1 轮心跳 9 次只有一次
	// 1142ms、其余 160–180ms，却让「前置在抖」在这条会话里永远成立，
	// 之后每次中继全灭都被归因成前置抖动、撤销失败记忆并换端点。
	// 现在只看**最近连续**的异常：成功且 ms < frontLaggyMs 清零，
	// 慢成功或失败都 ++；换端点随会话一起清零。
	slowStreak int
	// lastMs / maxMs 记成功心跳的延迟（0.2.169）。
	//
	// 只用来回答一个问题：这轮中继全灭时，前置是在抖还是好的。
	// 真机 0.2.168 的对照组说明「前置 893ms 的那一轮 3 中继全灭、170ms 的那一轮
	// 同一个中继立刻通过」—— 没有这个数字就只能靠人肉对比两份日志。
	lastMs int
	maxMs  int

	// onFlood 在 flaps 第一次达到 frontFlapFlood 时回调一次（0.2.167）。
	// 只回调一次：再回调也做同样的事（摘掉同一个端点），没有信息量。
	onFlood    func(flaps int)
	floodFired bool

	// idleReported 让「正常空闲重握手」只报一次（0.2.179）。
	idleReported bool

	// unresolved / healedFlaps 记「数了一次重握手，之后到底有没有再握上」（0.2.180）。
	//
	// unresolved=true 表示最近那次计数还没有握手应答来销账。任何一句 frontHealMarkers
	// 命中就把它退回一次（flaps--）、healedFlaps++ —— 也就是说：
	//
	//	真断会话：initiation 一直没应答 → 没人销账 → 计数一路涨到阈值 → 摘端点（照旧）
	//	健康会话：每次超时之后紧接着 `Received handshake response` → 退回 → 计数停在 0
	//
	// 这正是 0.2.179 真机里「数据面已通、egress=775KB/s，flaps 却在爬」的解法：
	// 那句话只说明**这一次尝试**超时，不说明会话不成立。
	unresolved  bool
	healedFlaps int

	// endpoint 是这份账记在哪个前置端点上（0.2.180）。
	//
	// 0.2.179 真机暴露的两笔账串了：同一轮里换端点重来时，`fw` 不重建，
	// 于是新端点（8.6.112.106，刚实测 577KB/s 达标）一上来就继承了上一个端点的
	// 5 次重握手，第 6 次一到就被摘掉 —— 它自己一次都没失败过。
	//
	// 换端点 = 换会话，账必须清零（见 noteEndpoint）。
	// 0.2.221 起连心跳账（ok/fail/streak/worst/rounds/lastMs/maxMs/healedFlaps/
	// idleReported/portFail）一起清 —— 0.2.180 只清了重握手那几项，换端点后
	// 旧端点的 maxMs 会让新端点的 laggy() 判据继承旧结论（真机 0.2.220 第 1 轮：
	// 旧端点心跳最大 908ms 触发「换端点重来」，新端点 10/10 全通 166–177ms，
	// 小结却被写成「心跳 10/10 通…最大 908ms 一直在抖」，再次撤销中继失败记忆
	// 并换端点，整轮 123.3s 失败）。
	endpoint string

	// portOK / portFail 记「控制器本身取不到」的次数（0.2.177）。
	//
	// 单独计数、**不计入 ok/fail/streak**：控制器连不上是「问题问不出来」，
	// 不是「前置答不上来」。把两者混在一起，0.2.163 的早判就会拿一条
	// `connection refused` 当成「整条链路在抖」。
	portOK   int
	portFail int

	// clipped 记「预算被裁短、压根没测出结论」的次数（0.2.244 真机回归修复）。
	//
	// 与 portFail 一样**不计入 ok/fail/streak**：预算不够时我们什么都没测到，
	// 不能拿它当「前置不通」的证据去摘端点。
	clipped int

	// apiPort 是**当前**这颗 mihomo 内核的 REST 端口（0.2.177）。
	//
	// 真机 0.2.176 的原文（这就是这一版要修的东西）：
	//
	//	[tunnel] [mihomo] RESTful API listening at: 127.0.0.1:42059     ← 换端点后新内核
	//	[tunnel] [front] 前置心跳 5 失败：控制器请求失败: Get "http://127.0.0.1:41667/…
	//	                 connect: connection refused（连续 1 次）
	//	[tunnel] 前置交接后数据面未通（第 1/3 次）：Timeout
	//	[tunnel] [front] 前置心跳 6 失败：Timeout（连续 2 次）
	//	[engine] 连接失败: 前置交接后数据面不通：第 1 次探测超时且前置心跳也不通
	//	[diag]   连接结束（成功=false） … 耗时=59.7s
	//
	// 41667 是**上一个**内核实例的端口：换端点重来会重建 mihomo，端口每次都不一样，
	// 而心跳 goroutine 是建内核时带着端口起来的，没人去更新它 —— 于是它一直敲
	// 一个已经关掉的端口，把「前置坏」写进结论。
	apiPort int
}

func newFrontWatch(report func(string)) *frontWatch {
	if report == nil {
		report = func(string) {}
	}
	return &frontWatch{report: report}
}

// observe 看一行内核日志；命中重握手就计数并打一行（带原始语句，便于对照）。
//
// 只在**命中**时打日志：正常连接下这些行一条都不会出现，所以不会刷屏。
func (w *frontWatch) observe(line string) {
	if w == nil {
		return
	}
	// 正常空闲重握手：只报第一次，之后一律不计数（0.2.179）。
	//
	// 为什么还要报一次：现场看日志的人需要知道「内核确实在重握手」，
	// 否则会以为链路一条重握手都没有；但它在健康链路上也会定期出现，
	// 所以只打一行、带一句说明，别让它冒充故障。
	if frontIdleLine(line) {
		w.mu.Lock()
		first := !w.idleReported
		w.idleReported = true
		w.mu.Unlock()
		if first {
			w.report("[front] 内核在重试握手（空闲超时触发，属正常维护；不计入「会话断了」）")
		}
		return
	}
	// 「又握上了」：把最近那次还没销账的重握手计数退回（0.2.180）。
	if frontHealLine(line) {
		w.mu.Lock()
		retract := w.unresolved
		var n, raw, healed int
		if retract {
			w.unresolved = false
			if w.flaps > 0 {
				w.flaps--
			}
			// rawFlaps 不回退：迟到应答只能销“已销账口径”，不能销 flood 账。
			w.healedFlaps++
			n, raw, healed = w.flaps, w.rawFlaps, w.healedFlaps
		}
		w.mu.Unlock()
		if retract {
			w.report(fmt.Sprintf(
				"[front] 重握手之后又收到握手应答（自愈）：已销账计数退回 %d 次（会话累计重握手 %d 次，累计已自愈 %d 次，不计入会话失效）",
				n, raw, healed))
		}
		return
	}
	if !frontFlapLine(line) {
		return
	}
	w.mu.Lock()
	w.flaps++
	w.rawFlaps++
	w.unresolved = true
	n := w.flaps
	raw := w.rawFlaps
	// 越过阈值时只触发一次（0.2.167）：这条会话已经坏到该被摘掉，
	// 再触发也只是重复摘同一个端点。
	// flood 必须看 rawFlaps：迟到应答不能销账，否则断一次、应一次就永久绕开摘端点。
	var fire func(int)
	if w.onFlood != nil && !w.floodFired && frontFlapVerdict(raw) {
		w.floodFired = true
		fire = w.onFlood
	}
	w.mu.Unlock()
	w.report(fmt.Sprintf("[front] 内核自报前置重握手（已销账 %d 次，会话累计 %d 次）：%s", n, raw, strings.TrimSpace(line)))
	if fire != nil {
		fire(raw)
	}
}

// setFloodHook 装上「重握手超标就把这条端点摘掉」的回调。
// 回调形参名只是名字，真正决定 flood 的是 rawFlaps（会话累计），不是可回退的 flaps。
func (w *frontWatch) setFloodHook(fn func(rawFlaps int)) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onFlood = fn
}

// noteEndpoint 记下这份账现在记在哪个前置端点上；换端点就把计数清零（0.2.180）。
//
// 真机 0.2.179 的原文（这就是要修的东西）：一轮里换端点重来之后，
//
//	[tunnel] [front] 内核自报前置重握手（第 6 次）：… Handshake did not complete after 5 seconds, retrying (try 2)
//	[tunnel] [front] 前置重握手 6 次（阈值 6）：这条会话已失效，摘掉端点 8.6.112.106:2408
//
// 而 8.6.112.106 是**刚换上的新端点**，上游实测 577KB/s 达标，它自己还没失败过一次 ——
// 那 6 次里有 5 次属于上一个端点。计数不归零 = 让新端点替旧端点背锅。
//
// 0.2.221：账不只是重握手那几项。心跳的 ok/fail/streak/worst/rounds/lastMs/maxMs、
// 自愈计数和「没问到」计数也都是这一条会话的账，换端点必须一起清 —— 否则旧端点的
// maxMs 会让 laggy() 在新端点上继续成立，把「前置一直在抖」的结论带过去。
func (w *frontWatch) noteEndpoint(ep string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if ep == w.endpoint {
		w.mu.Unlock()
		return
	}
	prev := w.endpoint
	w.endpoint = ep
	w.resetSessionLocked()
	w.mu.Unlock()
	if prev != "" && ep != "" {
		w.report(fmt.Sprintf(
			"[front] 换了前置端点（%s → %s）：心跳与重握手计数清零，新会话自己重新记账", prev, ep))
	}
}

// resetSessionLocked 把「这一条前置会话的账」全部清零（0.2.221）。
//
// 调用方必须持有 w.mu。只清统计字段，不动配置（report / onFlood / apiPort）。
// 换端点时调用；任何后续新增的会话统计字段都必须在这里一起清掉。
func (w *frontWatch) resetSessionLocked() {
	w.flaps = 0
	w.rawFlaps = 0
	w.ok = 0
	w.fail = 0
	w.streak = 0
	w.worst = 0
	w.rounds = 0
	w.lastMs = 0
	w.maxMs = 0
	w.slowStreak = 0
	w.healedFlaps = 0
	w.idleReported = false
	w.portOK = 0
	w.portFail = 0
	w.clipped = 0
	w.unresolved = false
	w.floodFired = false
}

// setAPIPort 记下当前内核的 REST 端口（0.2.177）。
//
// 每建一颗新内核都要调：端口是内核起的、每次都不一样，而心跳与交接探测都按
// 「当前端口」发请求。不更新就等于拿上一个内核的端口问这一个内核的事。
func (w *frontWatch) setAPIPort(port int) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.apiPort = port
	w.mu.Unlock()
}

// currentAPIPort 取当前内核的 REST 端口（没设置过返回 0）。
func (w *frontWatch) currentAPIPort() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.apiPort
}

// startHeartbeat 起一个 10 秒一拍、最多 120 秒的心跳，返回前不阻塞。
//
// 端口每拍**重新读一次**（0.2.177）：内核实例换掉之后，起内核时那一个端口就作废了。
// 读到别的端口说明这颗内核已经不是本 goroutine 服务的那颗 —— 直接退场，把位置让给
// 新实例起来的那个心跳，别在这里刷「connection refused」。
//
// 用连接自己的 ctx：用户点断开、看门狗重连都会把它取消，心跳跟着停。
func (w *frontWatch) startHeartbeat(ctx context.Context, apiPort int) {
	if w == nil || apiPort <= 0 || !subout.Running() {
		return
	}
	go func() {
		deadline := time.Now().Add(frontHeartbeatBudget)
		t := time.NewTicker(frontHeartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if time.Now().After(deadline) {
				return
			}
			port := w.currentAPIPort()
			if port <= 0 {
				return
			}
			if port != apiPort {
				// 内核换了一颗：本 goroutine 服务的端口已经不存在。
				return
			}
			msg, ms, err := subout.ProbeProxyDelayContext(ctx,
				port, subout.WarpBaseName, subout.TraceURLByIP, frontHeartbeatTimeout)
			if ctx.Err() != nil {
				return
			}
			w.noteHeartbeat(msg, ms, err)
		}
	}()
}

// noteHeartbeat 把一次后台心跳的结果记下来（0.2.220）。
//
// 必须先问 frontControllerDown：控制器不可达 = 「问题没问出去」，不能记成
// 「前置不通」。0.2.177 的合同在 probeNow 里守住了，后台心跳这支漏了 ——
// 0.2.219 真机：换端点重建内核，旧心跳还在敲旧端口 35673，得 connection refused，
// 被 note() 记成「前置心跳 5 失败」，小结写成「心跳 4/5 通（最长连续失败 1 次）」：
// 旧端点的 4 次成功和新端点的 1 次失败混成了一轮，读的人会以为前置有 1 次不通。
// 同一道分流，这里补上（0.2.177 的 notePortDown 不计入 ok/fail/streak）。
func (w *frontWatch) noteHeartbeat(msg string, ms int, err error) {
	if w == nil {
		return
	}
	if frontControllerDown(msg, err) {
		w.notePortDown(msg, err)
		return
	}
	w.note(ms, msg, err)
}

// frontLaggyVerdict 判断「这轮中继全灭，能不能归因到前置在抖」。
//
// 纯函数，便于用例钉住。判据有两条，都必须成立：
//
//	① 至少有一次成功心跳（没成功就是另一个问题：前置压根没通）
//	② 最近连续「慢成功或失败」达到 2 次（slowStreak ≥ 2）
//
// 0.2.169 的旧判据是「整轮最大延迟 ≥ frontLaggyMs」，一次尖峰就让这条会话
// 永远被算成「前置在抖」（真机第 1 轮 9 次心跳里仅 1 次 1142ms、其余
// 160–180ms，却让之后中继全灭一律归因抖动）。改成连续异常计数后，单次
// 尖峰不再一票终身；maxMs 只留作日志展示（laggy() 不再读它）。
func frontLaggyVerdict(okCount, slowStreak int) bool {
	if okCount <= 0 {
		return false
	}
	return slowStreak >= 2
}

// frontSpikeVerdict 判断「单次成功心跳 ≥ 1000ms」的独立高延迟判据（0.2.226）。
// 纯函数，便于单测钉住。调用方还必须确认「本轮中继全无 handshake complete」。
func frontSpikeVerdict(okCount, maxMs int) bool {
	if okCount <= 0 {
		return false
	}
	return maxMs >= frontSpikeMs
}

// frontJitterVerdict 汇总裁断「这一轮中继全灭能不能归因到前置抖动」（0.2.226）。
//
// 三条任一成立即可：
//   - 原判据 frontLaggyVerdict：最近连续慢/失败 ≥2 次（slowStreak ≥2）；
//   - 会话累计重握手 ≥ frontFlapsDead（会话已断）；
//   - 新增：单次成功心跳 ≥1000ms，且本轮所有中继都没有 handshake complete。
//
// 纯函数，便于单测钉住。haveRelayHandshake 传「本轮是否见过任意中继完成握手」。
func frontJitterVerdict(laggyNow bool, rawFlaps int, spikeNow, haveRelayHandshake bool) bool {
	if laggyNow || rawFlaps >= frontFlapsDead {
		return true
	}
	return spikeNow && !haveRelayHandshake
}

// spike 报告本轮是否出现过单次高延迟心跳（判定口径见 frontSpikeVerdict）。
func (w *frontWatch) spike() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return frontSpikeVerdict(w.ok, w.maxMs)
}

// laggy 报告这一轮前置是否一直在抖（判定口径见 frontLaggyVerdict）。
func (w *frontWatch) laggy() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return frontLaggyVerdict(w.ok, w.slowStreak)
}

// maxLatencyMs 返回这一轮观测到的最大成功心跳延迟（没有成功心跳则为 0）。
func (w *frontWatch) maxLatencyMs() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.maxMs
}

// slowStreakNow 返回当前连续「慢成功或失败」的次数（laggy() 的判定依据）。
func (w *frontWatch) slowStreakNow() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.slowStreak
}

// flapsNow 返回内核到目前为止自报了几次前置重握手（0.2.163）。
//
// 交接探测靠它下判断：内核**正在**重握手 = 这条 wireguard 会话已经断了，
// 再等 2 次探测（5 秒）也只是把时间送给同一个死法。
func (w *frontWatch) flapsNow() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flaps
}

// rawFlapsNow 返回自愈不回减的会话累计重握手次数。
// flood 阈值、frontSessionDead、前置会话早判都应该用这个口径。
func (w *frontWatch) rawFlapsNow() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rawFlaps
}

// frontProbeState 是「这一次心跳问出了什么」的三态（0.2.177）。
//
// 三态而不是 bool：`unknown`（控制器本身取不到）**不许**被读成「前置不通」。
// 0.2.176 真机就是这样被读错的 —— 见 frontWatch.apiPort 的注释。
type frontProbeState int

const (
	frontProbeUnknown frontProbeState = iota // 问不出来：控制器不可达 / 端口已换
	frontProbeOK                             // 前置此刻能过字节
	frontProbeDead                           // 问得到，但前置没让字节过去
)

// frontControllerDown 判断这次失败是不是「控制器本人都没接上」。
//
// 逐字对照真机 0.2.176 那一行：
//
//	前置心跳 5 失败：控制器请求失败: Get "http://127.0.0.1:41667/proxies/warp-base/delay…
//	                 dial tcp 127.0.0.1:41667: connect: connection refused
//
// 命中这些词就说明「问题没问出去」，与前置好坏无关。
func frontControllerDown(msg string, err error) bool {
	for _, m := range []string{
		"控制器请求失败",
		"connection refused",
		"Server closed",
		"use of closed network connection",
		"connect: network is unreachable",
	} {
		if strings.Contains(msg, m) {
			return true
		}
	}
	if err != nil {
		for _, m := range []string{"connection refused", "Server closed",
			"use of closed network connection"} {
			if strings.Contains(err.Error(), m) {
				return true
			}
		}
	}
	return false
}

// probeNow 立刻打一次心跳，返回「前置此刻能不能转发字节」（0.2.163 / 0.2.177）。
//
// 与后台心跳的分工：后台那个每 10 秒一拍、结果只进日志；这个由交接探测在
// 第 1 次超时之后主动调用，用来判定「到底是整条链路抖，还是内核出站这条腿坏」。
//
// 结果照样进 note()，计数与后台心跳共用一套，小结里的 3/3 不会因为多打两次
// 就变成 5/5 看不出含义。
//
// **返回三态**：控制器取不到时给 frontProbeUnknown，调用方据此继续等，
// 而不是判死（0.2.177）。
// 返回「此刻能不能转发字节」的判定，以及这次探测**实际用掉**的毫秒数（0.2.244：
// 调用方把它并入「前置交接探测」汇总行，免得这一段的耗时无处对账）。
func (w *frontWatch) probeNow(ctx context.Context, apiPort int) (frontProbeState, int) {
	if w == nil || apiPort <= 0 {
		return frontProbeUnknown, 0
	}
	// 0.2.244（审计 P0-a）：派生出自己的预算，判定改看 pctx ——
	// 整轮 ctx 还剩多少不再决定这次心跳能测多久。
	pctx, pcancel := context.WithTimeout(ctx, frontProbeNowTimeout*time.Millisecond)
	defer pcancel()

	// 0.2.244 真机回归修复：这次探测实际能用多久 = min(自己的预算, 整轮还剩下的)。
	// 只要比 frontHeartbeatTimeout 短，ProbeProxyDelayContext 就会把内核的 /delay
	// timeout 裁短（留 100ms 余量）—— 那时「没测出延迟」只能说明**我们给的时间
	// 不够**，不能判死。必须先把这种情况认出来，否则又是 1400ms 一批误杀。
	budget := frontProbeNowTimeout
	if dl, ok := ctx.Deadline(); ok {
		if left := int(time.Until(dl).Milliseconds()); left < budget {
			budget = left
		}
	}
	clipped := budget < frontHeartbeatTimeout+100

	start := time.Now()
	msg, ms, err := subout.ProbeProxyDelayContext(pctx,
		apiPort, subout.WarpBaseName, subout.TraceURLByIP, frontHeartbeatTimeout)
	hbMS := int(time.Since(start).Milliseconds())
	// 自己那条预算用尽（整轮 ctx 还活着）= 这次心跳没有结论，不算失败。
	if pctx.Err() != nil {
		return frontProbeUnknown, hbMS
	}
	if frontControllerDown(msg, err) {
		w.notePortDown(msg, err)
		return frontProbeUnknown, hbMS
	}
	ok := err == nil && ms > 0
	if !ok && clipped {
		w.noteClipped(msg, err, budget)
		return frontProbeUnknown, hbMS
	}
	w.note(ms, msg, err)
	if ok {
		return frontProbeOK, hbMS
	}
	return frontProbeDead, hbMS
}

// noteClipped 记一次「预算被裁短、没测出结论」：单独一行、**不计入心跳成败**。
func (w *frontWatch) noteClipped(msg string, err error, budget int) {
	if msg == "" {
		if err != nil {
			msg = err.Error()
		} else {
			msg = "内核回 0ms（未测出延迟）"
		}
	}
	w.mu.Lock()
	w.clipped++
	n := w.clipped
	w.mu.Unlock()
	w.report(fmt.Sprintf(
		"[front] 前置心跳被裁切超时（第 %d 次，预算只剩 %dms < %dms）：%s —— 不计入心跳成败，不判死（0.2.244）",
		n, budget, frontHeartbeatTimeout+100, msg))
}

// notePortDown 记一次「控制器不可达」：单独一行、**不计入心跳成败**。
func (w *frontWatch) notePortDown(msg string, err error) {
	if msg == "" && err != nil {
		msg = err.Error()
	}
	w.mu.Lock()
	w.portFail++
	n := w.portFail
	w.mu.Unlock()
	w.report(fmt.Sprintf(
		"[front] 前置心跳未取到（第 %d 次）：%s —— 控制器不可达，不计入心跳成败（0.2.177）", n, msg))
}

// note 记一次心跳结果并打一行日志。
func (w *frontWatch) note(ms int, msg string, err error) {
	w.mu.Lock()
	w.rounds++
	round := w.rounds
	if err == nil && ms > 0 {
		w.ok++
		w.streak = 0
		w.lastMs = ms
		if ms > w.maxMs {
			w.maxMs = ms
		}
		// 慢成功算一次异常，快成功才清零（0.2.2xx）。
		if ms >= frontLaggyMs {
			w.slowStreak++
		} else {
			w.slowStreak = 0
		}
	} else {
		w.fail++
		w.streak++
		w.slowStreak++
		if w.streak > w.worst {
			w.worst = w.streak
		}
	}
	flaps := w.flaps
	streak := w.streak
	w.mu.Unlock()

	if err == nil && ms > 0 {
		w.report(fmt.Sprintf("[front] 前置心跳 %d：%d ms（内核自报重握手 %d 次）", round, ms, flaps))
		return
	}
	if msg == "" {
		if err != nil {
			msg = err.Error()
		} else {
			msg = "未知失败"
		}
	}
	w.report(fmt.Sprintf("[front] 前置心跳 %d 失败：%s（连续 %d 次，内核自报重握手 %d 次）",
		round, msg, streak, flaps))
}

// summary 返回一行小结（连接流程结束时打，哪怕中途失败）。
func (w *frontWatch) summary() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	// 只有自愈次数、没有任何心跳和存活计数时**也要打**（0.2.180）：
	// 「重握手 0 次、另有 3 次自愈」是一个结论，不能因为 flaps 为 0 就整行消失。
	// 0.2.244：只有「预算被裁短」这一条账时也要打 —— 不然那几次心跳在日志里
	// 连落点都没有，只剩「心跳 0/0 通」的空行。
	if w.rounds == 0 && w.flaps == 0 && w.healedFlaps == 0 && w.clipped == 0 {
		return ""
	}
	// 0.2.224：同时打两个口径。flaps 是已销账（自愈会回退），rawFlaps 是会话
	// 累计（只增不减）；只打 flaps 时读者分不清「内核没重握手」和「重握手被自愈销账了」。
	base := fmt.Sprintf("[front] 前置小结：心跳 %d/%d 通（最长连续失败 %d 次），内核自报重握手 %d 次（已销账口径）/ 会话累计 %d 次",
		w.ok, w.ok+w.fail, w.worst, w.flaps, w.rawFlaps)
	if w.healedFlaps > 0 {
		// 必须写出来（0.2.180）：否则「重握手 0 次」会被读成「内核一次没重握手」，
		// 而实际是重握手之后每次都被应答销账了 —— 这两种情况的下一刀完全不同。
		base += fmt.Sprintf("；另有 %d 次重握手后自愈（已销账，不计）", w.healedFlaps)
	}
	if w.portFail > 0 {
		// 有端口失效时**必须写出来**：否则「心跳 4/6 通」会被读成「前置有两次不通」。
		base += fmt.Sprintf("；另有 %d 次没问到（控制器不可达，不计）", w.portFail)
	}
	if w.clipped > 0 {
		// 同上：预算被裁短的那些既不是通也不算不通，不写出来就会凭空少几次。
		base += fmt.Sprintf("；另有 %d 次预算被裁短没测出结论（不计）", w.clipped)
	}
	if w.slowStreak >= 2 {
		base += fmt.Sprintf("；连续慢/失败 %d 次", w.slowStreak)
	}
	return base
}

// logSummary 把 summary 打出去（空则什么都不打）。
func (w *frontWatch) logSummary() {
	if s := w.summary(); s != "" {
		w.report(s)
	}
}

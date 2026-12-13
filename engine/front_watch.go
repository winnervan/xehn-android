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
	frontHeartbeatEvery   = 10 * time.Second
	frontHeartbeatBudget  = 120 * time.Second
	frontHeartbeatTimeout = 2500 // 毫秒，与交接后的首次验证同一个预算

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
)

// frontFlapMarkers 是内核自报「这条 wireguard 会话断了」的原话。
//
// 逐字取自真机日志（2026-12-11/12 多轮）：
//
//	[WG](warp-base) peer(…) - Retrying handshake because we stopped hearing back after 15 seconds
//	[WG](warp-base) peer(…) - Handshake did not complete after 5 seconds, retrying (try 2)
//
// 只认这两句：其它 `Received handshake response` / `Sending keepalive packet` 是
// 正常链路维护，数进来就会把「健康」误判成「抖动」。
var frontFlapMarkers = []string{
	"Retrying handshake because we stopped hearing back",
	"Handshake did not complete after",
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
// 纯函数，便于用例把阈值钉住。
func frontFlapVerdict(flaps int) bool {
	return flaps >= frontFlapFlood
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

// frontWatch 汇总前置的两类旁证。
type frontWatch struct {
	report func(string)

	mu     sync.Mutex
	flaps  int // 内核自报的重握手次数
	ok     int // 心跳探测成功次数
	fail   int // 心跳探测失败次数
	streak int // 当前连续失败次数
	worst  int // 连续失败的最大值
	rounds int // 心跳轮次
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
	if w == nil || !frontFlapLine(line) {
		return
	}
	w.mu.Lock()
	w.flaps++
	n := w.flaps
	// 越过阈值时只触发一次（0.2.167）：这条会话已经坏到该被摘掉，
	// 再触发也只是重复摘同一个端点。
	var fire func(int)
	if w.onFlood != nil && !w.floodFired && frontFlapVerdict(n) {
		w.floodFired = true
		fire = w.onFlood
	}
	w.mu.Unlock()
	w.report(fmt.Sprintf("[front] 内核自报前置重握手（第 %d 次）：%s", n, strings.TrimSpace(line)))
	if fire != nil {
		fire(n)
	}
}

// setFloodHook 装上「重握手超标就把这条端点摘掉」的回调。
func (w *frontWatch) setFloodHook(fn func(flaps int)) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onFlood = fn
}

// startHeartbeat 起一个 10 秒一拍、最多 120 秒的心跳，返回前不阻塞。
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
			msg, ms, err := subout.ProbeProxyDelay(
				apiPort, subout.WarpBaseName, subout.TraceURLByIP, frontHeartbeatTimeout)
			w.note(ms, msg, err)
		}
	}()
}

// frontLaggyVerdict 判断「这轮中继全灭，能不能归因到前置在抖」。
//
// 纯函数，便于用例钉住。判据只有两条，都必须成立：
//
//	① 至少有一次成功心跳（没成功就是另一个问题：前置压根没通）
//	② 观测到的最大延迟达到 frontLaggyMs
//
// 真机 0.2.168 那一轮是 893ms，健康轮是 170ms。
func frontLaggyVerdict(okCount, maxMs int) bool {
	if okCount <= 0 {
		return false
	}
	return maxMs >= frontLaggyMs
}

// laggy 报告这一轮前置是否一直在抖（判定口径见 frontLaggyVerdict）。
func (w *frontWatch) laggy() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return frontLaggyVerdict(w.ok, w.maxMs)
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

// probeNow 立刻打一次心跳，返回「前置此刻能不能转发字节」（0.2.163）。
//
// 与后台心跳的分工：后台那个每 10 秒一拍、结果只进日志；这个由交接探测在
// 第 1 次超时之后主动调用，用来判定「到底是整条链路抖，还是内核出站这条腿坏」。
//
// 结果照样进 note()，计数与后台心跳共用一套，小结里的 3/3 不会因为多打两次
// 就变成 5/5 看不出含义。
func (w *frontWatch) probeNow(apiPort int) bool {
	if w == nil || apiPort <= 0 {
		return false
	}
	msg, ms, err := subout.ProbeProxyDelay(
		apiPort, subout.WarpBaseName, subout.TraceURLByIP, frontHeartbeatTimeout)
	ok := err == nil && ms > 0
	w.note(ms, msg, err)
	return ok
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
	} else {
		w.fail++
		w.streak++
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
	if w.rounds == 0 && w.flaps == 0 {
		return ""
	}
	return fmt.Sprintf("[front] 前置小结：心跳 %d/%d 通（最长连续失败 %d 次），内核自报重握手 %d 次",
		w.ok, w.ok+w.fail, w.worst, w.flaps)
}

// logSummary 把 summary 打出去（空则什么都不打）。
func (w *frontWatch) logSummary() {
	if s := w.summary(); s != "" {
		w.report(s)
	}
}

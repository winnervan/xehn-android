package engine

import (
	"testing"
	"time"
)

// TestFrontProbeEarlyVerdict 钉住 0.2.163 的判据：第 1 次交接探测超时之后，
// 什么时候该继续等剩下的探测，什么时候该立刻换端点。
//
// 这两档直接换算成用户感受到的秒数（真机 0.2.162 第 3 轮）：
//
//	前置心跳 1：651 ms（内核自报重握手 1 次）
//	前置交接后数据面未通（第 1/3 次）：Timeout
//	[WG](warp-base) peer(…) - Sending handshake initiation
//	前置交接后数据面未通（第 2/3 次）：Timeout
//	前置交接后数据面未通（第 3/3 次）：Timeout
//	前置 8.6.112.238:2408 交接后不转发（第 1/2 次）：换端点重来
//
// 也就是说：内核**已经**说自己重握手了，后面那两次探测（5 秒）一个字的新信息
// 都没产生。谁要是把这一档改回「一律等满 3 次」，这条用例立刻红。
func TestFrontProbeEarlyVerdict(t *testing.T) {
	cases := []struct {
		name  string
		flaps int
		state frontProbeState
		want  frontProbeVerdict
		why   string
	}{
		{
			name:  "内核已重握手",
			flaps: 1,
			state: frontProbeOK, // 心跳此刻居然还通，但会话已经断过
			want:  frontProbeDeadFlaps,
			why:   "会话断过就要判死：历史上这类会话自愈要 ~30s，等不起",
		},
		{
			name:  "内核重握手且心跳也不通",
			flaps: 2,
			state: frontProbeDead,
			want:  frontProbeDeadFlaps,
			why:   "flaps 档优先：它给的原因更具体（会话断），不要退化成泛泛的「链路抖」",
		},
		{
			name:  "内核没自报但心跳挂了",
			flaps: 0,
			state: frontProbeDead,
			want:  frontProbeDeadHeartbeat,
			why:   "整条链路在抖，再探测两次同样没有信息量",
		},
		{
			name:  "内核没自报、心跳还通",
			flaps: 0,
			state: frontProbeOK,
			want:  frontProbeKeepWaiting,
			why:   "内核出站可能只是还没接管：这种情况是可能自己好的，必须给它剩下的探测",
		},
		{
			name:  "心跳问不出来（控制器不可达）",
			flaps: 0,
			state: frontProbeUnknown,
			want:  frontProbeKeepWaiting,
			why:   "0.2.176 真机：端口换成 42059 而心跳还在敲 41667（connection refused）被读成「链路抖」，白等 59.7s",
		},
	}
	for _, c := range cases {
		if got := frontProbeVerdictOf(c.flaps, c.state); got != c.want {
			t.Errorf("%s：判成 %v，应为 %v —— %s", c.name, got, c.want, c.why)
		}
	}
}

// TestFrontProbeEarlyVerdictOnlyAppliesToFirstTry 守「只在第 1 次之后判」这条边界。
//
// 判据的收益全在「不打没用处的第 2、3 次」。如果哪天有人把它挪到第 i 次之后，
// 第 1 次就得先白等，收益直接归零；如果挪到循环外面，则第 1 次通的时候也会被
// 误判成死（明明已经好了）。所以这里同时钉住两个常量关系。
func TestFrontProbeEarlyVerdictOnlyAppliesToFirstTry(t *testing.T) {
	// 有「剩余次数」可省，判据才有意义。
	if frontProbeTries <= 1 {
		t.Fatalf("frontProbeTries=%d：探测只有 1 次，后半段提速没有作用对象", frontProbeTries)
	}
	// 省下来的时间必须是真的：剩余次数 × 单次预算。
	per := time.Duration(frontProbeTimeoutMs) * time.Millisecond
	saved := per * time.Duration(frontProbeTries-1)
	if saved < 2*time.Second {
		t.Fatalf("最多只省下 %v：这点时间不值得引入一档判据（真机实测省 5s）", saved)
	}
	// 早判之后总耗时必须仍小于出口预热窗口，否则这条链路本身就没意义。
	if worst := per * 2; worst >= nativeOpenVPNWarmupWindow {
		t.Fatalf("早判后最坏 %v 已接近/超过出口预热窗口 %v", worst, nativeOpenVPNWarmupWindow)
	}
}

// TestFrontFlapFloodThreshold 是 0.2.167 的**行为合同**。
//
// 真机 0.2.166 第 3 轮：`内核自报前置重握手` 数到 **22 次**，中间连着
// `Handshake did not complete after 5 seconds, retrying (try 2…19)` ——
// wireguard 一直在握不上手。可心跳那几次偏偏通（170ms），于是这条端点既没被
// 判死也没被遗忘，下一轮又从缓存排到最前（实测 2081 → 1511 → 571 KB/s 一路掉）。
//
// 判据必须**在健康轮次不误触发**：健康时 flaps 是 0–1 次。
func TestFrontFlapFloodThreshold(t *testing.T) {
	if frontFlapVerdict(0) || frontFlapVerdict(1) || frontFlapVerdict(2) {
		t.Fatal("0~2 次重握手属于正常抖动/空闲重握手，不该判坏")
	}
	if !frontFlapVerdict(frontFlapFlood) {
		t.Fatalf("%d 次（阈值）必须判坏", frontFlapFlood)
	}
	if !frontFlapVerdict(22) {
		t.Fatal("真机那 22 次必须判坏 —— 这正是这一版要抓的")
	}
	// 阈值不能低到把已知的正常行为（§6 第 1 条）算进去。
	if frontFlapFlood < 3 {
		t.Fatalf("阈值 %d 太低：会把正常空闲重握手误判成坏会话", frontFlapFlood)
	}
}

// TestFrontWatchFloodFiresOnce 钉住「只回调一次」。
//
// 陆续数到 22 次时如果每次都回调，就会反复摘同一个端点、反复打日志；
// 而摘除动作本身没有累积效果（第一次就摘干净了）。
func TestFrontWatchFloodFiresOnce(t *testing.T) {
	var calls []int
	w := newFrontWatch(func(string) {})
	w.setFloodHook(func(rawFlaps int) { calls = append(calls, rawFlaps) })

	line := "[mihomo] [WG](warp-base) peer(…) - " +
		"Handshake did not complete after 5 seconds, retrying (try 2)"
	for i := 0; i < 22; i++ {
		w.observe(line)
	}

	if len(calls) != 1 {
		t.Fatalf("回调应只发生一次，实际 %d 次：%v", len(calls), calls)
	}
	if calls[0] != frontFlapFlood {
		t.Fatalf("回调应在第 %d 次时触发，实际第 %d 次", frontFlapFlood, calls[0])
	}
	if got := w.flapsNow(); got != 22 {
		t.Fatalf("flaps 应照常数到 22，实际 %d", got)
	}
}

// TestFrontWatchNoFloodHookIsSafe 守「没装回调时不许 panic」。
func TestFrontWatchNoFloodHookIsSafe(t *testing.T) {
	w := newFrontWatch(func(string) {})
	for i := 0; i < 10; i++ {
		// 用「握手没完成」——那才是会话真断了（0.2.179：空闲重握手不再计数）。
		w.observe("[mihomo] [WG](warp-base) peer(…) - Handshake did not complete after 5 seconds, retrying (try 2)")
	}
	if got := w.flapsNow(); got != 10 {
		t.Fatalf("计数应照常，实际 %d", got)
	}
}

// TestFrontWatchFlapsNow 钉住 flapsNow 的读法：nil 安全、计数与 observe 一致。
//
// 交接探测会在网络坏掉的时刻调用它，那一刻最容易出问题的就是「fw 还是 nil」
// （比如订阅模式那条路径没有起 watch）。这里把 nil 的行为钉死成 0 = 不判死，
// 免得 nil 被当成「有 flap」而误换端点。
func TestFrontWatchFlapsNow(t *testing.T) {
	var nilWatch *frontWatch
	if got := nilWatch.flapsNow(); got != 0 {
		t.Fatalf("nil watch 的 flapsNow 应为 0（不判死），实际 %d", got)
	}

	w := newFrontWatch(func(string) {})
	if got := w.flapsNow(); got != 0 {
		t.Fatalf("新建 watch 的 flapsNow 应为 0，实际 %d", got)
	}
	// 正常维护行不该被算成 flap —— 算进来的话每次连接都会误判成「会话已断」。
	w.observe("[mihomo] [WG](warp-base) peer(bmXO…fgyo) - Sending keepalive packet")
	w.observe("[mihomo] [WG](warp-base) peer(bmXO…fgyo) - Received handshake response")
	if got := w.flapsNow(); got != 0 {
		t.Fatalf("正常维护行被算成重握手了（%d 次）：每次连接都会误换端点", got)
	}
	// 真机原文（握手没完成 = 会话真的断了），必须算。
	w.observe("[mihomo] [WG](warp-base) peer(bmXO…fgyo) - " +
		"Handshake did not complete after 5 seconds, retrying (try 2)")
	if got := w.flapsNow(); got != 1 {
		t.Fatalf("真机那句重握手没被计数，实际 %d", got)
	}
	// 而空闲那句（§6 第 1 条：正常维护）不许算 —— 0.2.179 的判据就在这条线上。
	w.observe("[mihomo] [WG](warp-base) peer(bmXO…fgyo) - " +
		"Retrying handshake because we stopped hearing back after 15 seconds")
	if got := w.flapsNow(); got != 1 {
		t.Fatalf("空闲重握手被算成断线了（%d 次）：会把健康端点摘掉", got)
	}
}

// TestFrontLaggyVerdict 是 0.2.169 的**行为合同**。
//
// 真机 0.2.168 同一份日志里，同一个中继 `jp-39.111.147.54-1195` 两轮两种结果：
//
//	失败轮  [front] 前置心跳 1：893 ms（内核自报重握手 1 次）
//	        中继 … 未能起来（出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）
//	成功轮  [front] 前置心跳 1：170 ms
//	        中继 … 预热通过（第 2 个候选先到）
//
// 所以「3 个中继同时全灭」不一定是节点的结论 —— 前置抖的时候 20s 窗口根本不够。
// 这条判据决定了那种轮次是「换端点重来」还是「换节点」，直接影响用户多等多久。
func TestFrontLaggyVerdict(t *testing.T) {
	cases := []struct {
		name       string
		okCount    int
		slowStreak int
		want       bool
		why        string
	}{
		{"健康轮", 2, 0, false, "最近心跳都很快，不该拿来解释中继超时"},
		{"单次尖峰", 2, 1, false, "单次慢/失败不再一票终身，中继可能恰好撞在那一下"},
		{"连续两次异常", 1, 2, true, "最近连续慢/失败两次才算「前置在抖」"},
		{"连续三次异常", 3, 3, true, "连续异常越多越确定"},
		{"一次都没成功", 0, 9, false, "前置压根没通是另一个问题，不能算「抖」"},
		{"多次都很快", 5, 0, false, "全部健康"},
	}
	for _, c := range cases {
		if got := frontLaggyVerdict(c.okCount, c.slowStreak); got != c.want {
			t.Errorf("%s（ok=%d slowStreak=%d）判成 %v，应为 %v —— %s",
				c.name, c.okCount, c.slowStreak, got, c.want, c.why)
		}
	}
}

// TestFrontWatchTracksLatency 钉住 frontWatch 真的在记延迟。
//
// 判据再对，没有数字也没用：maxLatencyMs / laggy 必须真的被 note() 更新。
func TestFrontWatchTracksLatency(t *testing.T) {
	w := newFrontWatch(func(string) {})
	if w.laggy() {
		t.Fatal("一次心跳都没打过就判抖：会把「还没测」当成「在抖」")
	}
	if got := w.maxLatencyMs(); got != 0 {
		t.Fatalf("初始 maxLatencyMs 应为 0，实际 %d", got)
	}

	w.note(170, "", nil)
	if w.laggy() {
		t.Fatal("170ms 被判成抖：健康前置就是这个量级")
	}
	w.note(893, "", nil)
	if w.laggy() {
		t.Fatal("单次 893ms 就被判成抖：单次尖峰不再一票终身")
	}
	if got := w.maxLatencyMs(); got != 893 {
		t.Fatalf("maxLatencyMs 应为 893，实际 %d", got)
	}
	// 再来一次慢（或失败）才成立：最近连续异常 ≥2。
	w.note(900, "", nil)
	if !w.laggy() {
		t.Fatal("连续两次慢还没被判成抖")
	}
	// 快成功清零：单次尖峰之后恢复健康，laggy 要能回落。
	w.note(170, "", nil)
	if w.laggy() {
		t.Fatal("一次 170ms 快成功没有把连续异常清零")
	}
	if got := w.maxLatencyMs(); got != 900 {
		t.Fatalf("快成功不应回退 maxLatencyMs，实际 %d", got)
	}
	// 慢成功 + 失败各一次也算连续两次异常。
	w.note(893, "", nil)
	w.note(0, "Timeout", nil)
	if !w.laggy() {
		t.Fatal("慢成功 + 连续失败应判成抖")
	}

	// nil 不能 panic（订阅模式那条路径不起 watch）。
	var nilW *frontWatch
	if nilW.laggy() || nilW.maxLatencyMs() != 0 || nilW.slowStreakNow() != 0 {
		t.Fatal("nil watch 应安全返回 false / 0")
	}
}

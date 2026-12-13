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
		name        string
		flaps       int
		heartbeatOK bool
		want        frontProbeVerdict
		why         string
	}{
		{
			name:        "内核已重握手",
			flaps:       1,
			heartbeatOK: true, // 心跳此刻居然还通，但会话已经断过
			want:        frontProbeDeadFlaps,
			why:         "会话断过就要判死：历史上这类会话自愈要 ~30s，等不起",
		},
		{
			name:        "内核重握手且心跳也不通",
			flaps:       2,
			heartbeatOK: false,
			want:        frontProbeDeadFlaps,
			why:         "flaps 档优先：它给的原因更具体（会话断），不要退化成泛泛的「链路抖」",
		},
		{
			name:        "内核没自报但心跳挂了",
			flaps:       0,
			heartbeatOK: false,
			want:        frontProbeDeadHeartbeat,
			why:         "整条链路在抖，再探测两次同样没有信息量",
		},
		{
			name:        "内核没自报、心跳还通",
			flaps:       0,
			heartbeatOK: true,
			want:        frontProbeKeepWaiting,
			why:         "内核出站可能只是还没接管：这种情况是可能自己好的，必须给它剩下的探测",
		},
	}
	for _, c := range cases {
		if got := frontProbeVerdictOf(c.flaps, c.heartbeatOK); got != c.want {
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
	w.setFloodHook(func(flaps int) { calls = append(calls, flaps) })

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
		w.observe("[mihomo] [WG](warp-base) peer(…) - Retrying handshake because we stopped hearing back after 15 seconds")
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
	// 真机原文，必须算。
	w.observe("[mihomo] [WG](warp-base) peer(bmXO…fgyo) - " +
		"Retrying handshake because we stopped hearing back after 15 seconds")
	if got := w.flapsNow(); got != 1 {
		t.Fatalf("真机那句重握手没被计数，实际 %d", got)
	}
}

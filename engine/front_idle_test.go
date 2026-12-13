package engine

// 「正常空闲重握手不许被当成会话断了」（0.2.179）。
//
// 这一条是 §6 第 1 条早就证伪过的假设被重新捡了起来：keepalive 不引发回包，
// 内核那个 15 秒计时器看的是「有没有收到任何入站包」，所以**健康链路上它也会
// 定期出现**。可用作判据的只有 `Handshake did not complete after`。

import "testing"

// TestFrontIdleRetryNotCounted 守「空闲重握手不计入 flaps」。
func TestFrontIdleRetryNotCounted(t *testing.T) {
	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })

	idle := "[mihomo] [WG](warp-base) peer(x) - Retrying handshake because we stopped hearing back after 15 seconds"
	for i := 0; i < 10; i++ { // 真机一轮里能出现十几次
		w.observe(idle)
	}
	if got := w.flapsNow(); got != 0 {
		t.Fatalf("空闲重握手被数成 %d 次，应为 0 —— 0.2.177 就是靠它把健康端点摘掉的", got)
	}
	if frontFlapVerdict(w.flapsNow()) {
		t.Fatal("空闲重握手不该触发「摘端点」")
	}
	if len(lines) != 1 {
		t.Fatalf("应当只报一次（说明性），实际 %d 行：%v", len(lines), lines)
	}
}

// TestFrontRealHandshakeFailureStillCounts 守「真断还会被数」。
//
// 上一版删的是**判据**，不是能力：`Handshake did not complete after` 必须照数，
// 否则 frontFlapFlood（摘端点）与 0.2.163 的早判都会失效。
func TestFrontRealHandshakeFailureStillCounts(t *testing.T) {
	w := newFrontWatch(func(string) {})
	real := "[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying (try 3)"
	for i := 0; i < frontFlapFlood; i++ {
		w.observe(real)
	}
	if got := w.flapsNow(); got != frontFlapFlood {
		t.Fatalf("真失败数成 %d 次，应为 %d", got, frontFlapFlood)
	}
	if !frontFlapVerdict(w.flapsNow()) {
		t.Fatalf("%d 次真失败必须触发摘端点", frontFlapFlood)
	}
}

// TestFrontIdleAndRealTogether 守两种行混在一起时的口径。
//
// 真机日志里这两句是交替出现的：计数只该认后者，前者只留一行说明。
func TestFrontIdleAndRealTogether(t *testing.T) {
	w := newFrontWatch(func(string) {})
	w.observe("[WG](warp-base) peer(x) - Retrying handshake because we stopped hearing back after 15 seconds")
	w.observe("[WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying (try 2)")
	w.observe("[WG](warp-base) peer(x) - Retrying handshake because we stopped hearing back after 15 seconds")
	if got := w.flapsNow(); got != 1 {
		t.Fatalf("flaps = %d，应为 1（只数真失败）", got)
	}
}

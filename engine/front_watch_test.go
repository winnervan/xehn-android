package engine

import (
	"errors"
	"strings"
	"testing"
)

// TestFrontFlapDetector 钉住「哪几句内核日志才算前置断了」（0.2.159）。
//
// 这两句话是逐字从真机日志抄的，所以用例里也用逐字原文：一旦 mihomo 改了措辞，
// 这里会先失败，而不是等下一轮真机日志里「心跳全是通的、重握手 0 次」再回头查。
func TestFrontFlapDetector(t *testing.T) {
	flaps := []string{
		"[WG](warp-base) peer(abc) - Handshake did not complete after 5 seconds, retrying (try 2)",
		// mihomo 把 (try N) 的 N 越加越大时会换行写，前缀一样就算。
		"Handshake did not complete after 5 seconds, retrying (try 18)",
	}
	for _, line := range flaps {
		if !frontFlapLine(line) {
			t.Errorf("这句是前置断了，必须认出来：%q", line)
		}
	}
	healthy := []string{
		// 0.2.179：这句是**正常空闲维护**（§6 第 1 条已证伪它当故障用）。
		// 真机上它一边刷、链路一边在 336KB/s 传字节，数进来就会摘掉健康端点。
		"[mihomo] [WG](warp-base) peer(...) - Retrying handshake because we stopped hearing back after 15 seconds",
		"[WG](warp-base) peer(...) - Sending keepalive packet",
		"[WG](warp-base) peer(...) - Received handshake response",
		"[WG](warp-base) peer(...) - Sending handshake initiation",
		"[内核] 配置与当前生效的一致，跳过整份替换（不重建出站）",
		"[mihomo] [OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m47s",
		"",
	}
	for _, line := range healthy {
		if frontFlapLine(line) {
			t.Errorf("这句是正常链路维护，不能算断：%q", line)
		}
	}
}

// TestFrontWatchSummary 钉住小结的口径：没有心跳也没有重握手时**不打**（免得每轮
// 连接都多一行噪音），有任一数据时把「通/总、最长连续失败、重握手次数」都写出来。
func TestFrontWatchSummary(t *testing.T) {
	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })

	if got := w.summary(); got != "" {
		t.Fatalf("一条数据都没有时不该打小结，实际 %q", got)
	}
	w.logSummary()
	if len(lines) != 0 {
		t.Fatalf("空小结不该落日志，实际 %v", lines)
	}

	// 心跳：通、通、连续两次失败。
	w.note(120, "", nil)
	w.note(180, "", nil)
	w.note(0, "Timeout", nil)
	w.note(0, "", errors.New("控制器未就绪"))
	// 内核自报一次重握手（同时要落一行带原文的日志）。
	w.observe("[WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying (try 3)")

	s := w.summary()
	for _, want := range []string{"心跳 2/4 通", "最长连续失败 2 次", "重握手 1 次"} {
		if !strings.Contains(s, want) {
			t.Errorf("小结里应含 %q，实际 %q", want, s)
		}
	}
	// 心跳失败要带上失败原因（err 为空时用 msg），否则现场无法判断是哪一类。
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "Timeout") || !strings.Contains(joined, "控制器未就绪") {
		t.Errorf("心跳失败必须写清原因，实际：\n%s", joined)
	}
	if !strings.Contains(joined, "Handshake did not complete") {
		t.Errorf("重握手那一行必须带内核原文，实际：\n%s", joined)
	}
	// 只有 observe 命中的行才计数：健康行不能把 flaps 顶上去。
	w.observe("[WG](warp-base) peer(x) - Sending keepalive packet")
	if got := w.summary(); !strings.Contains(got, "重握手 1 次") {
		t.Errorf("健康日志不该被算成重握手，实际 %q", got)
	}
}

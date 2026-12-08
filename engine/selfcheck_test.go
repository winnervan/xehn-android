package engine

import "testing"

// TestSelfcheckVerdict 钉住 [selfcheck] 的四条结论。
//
// 这四条的边界是 docs/kb-index.md 用真机日志反推出来的，改阈值等于改判据，
// 所以让测试把它们钉死：以后谁调 selfcheckGoodBps，这里必须一起改。
func TestSelfcheckVerdict(t *testing.T) {
	const good = selfcheckGoodBps // 1 MB/s
	cases := []struct {
		name     string
		upstream int64
		tunnel   int64
		egress   int64
		verdict  string
	}{
		// 两档都低：端点抽奖 / 运营商。0.2.110 的 5 Mbps 端点就是这一格。
		{"both slow", good / 8, good / 4, 0, "upstream_low"},
		// 上游高、隧道低：本机转发段。0.2.107 的 9615 vs 500 KB/s 就是这一格。
		{"upstream fast tunnel slow", good * 8, good / 2, 0, "forward_slow"},
		// 隧道够快：链没问题。
		{"ok", good * 4, good * 2, 0, "ok"},
		// 没有上游基线（订阅/直连节点）时不能下「换节点」的结论。
		{"no baseline", 0, good / 4, 0, "tunnel_slow_no_baseline"},
		// 测不出来 ≠ 慢。
		{"unreachable", good, 0, 0, "tunnel_unreachable"},
		// 真机原样：WARP 前置 10 MB/s，JP 出口节点自测 263 KB/s，隧道 249 KB/s。
		// 结论必须是「出口节点是瓶颈」，而不是「本机转发慢」。
		{"egress is the cap", 10361 * 1024, 249 * 1024, 263 * 1024, "egress_limited"},
		// 同上但出口自测 5 MB/s 而隧道只有 200 KB/s：这才是我们转发段的问题。
		{"egress fast tunnel slow", 10361 * 1024, 200 * 1024, 5 * 1024 * 1024, "forward_slow"},
	}
	for _, c := range cases {
		got, hint := selfcheckVerdict(c.upstream, c.tunnel, c.egress)
		if got != c.verdict {
			t.Fatalf("%s: verdict=%q，期望 %q（hint=%q）", c.name, got, c.verdict, hint)
		}
		if hint == "" {
			t.Fatalf("%s: hint 不能为空 —— 结论要能直接贴给用户看", c.name)
		}
	}
}

// TestSelfcheckKBPerSec 钉住「0 不是 0KB/s」：日志里写着 0KB/s 会被读成
// 「测了，结果是 0」，而事实是「没测出来」。
func TestSelfcheckKBPerSec(t *testing.T) {
	if got := kbPerSec(0); got != "n/a" {
		t.Fatalf("0 应该写成 n/a，得到 %q", got)
	}
	if got := kbPerSec(-1); got != "n/a" {
		t.Fatalf("负数应该写成 n/a，得到 %q", got)
	}
	if got := kbPerSec(2048 * 1024); got != "2048KB/s" {
		t.Fatalf("2048 KB/s 写成 %q", got)
	}
}

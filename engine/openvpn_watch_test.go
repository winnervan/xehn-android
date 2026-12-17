package engine

import (
	"strings"
	"testing"

	"github.com/xhwarp/android-engine/subout"
)

// TestOpenVPNDedLineDetector 逐字钉住「哪一句内核日志才算中继真的死了」（0.2.160）。
//
// 这句话在真机上出现过两种出口名（首选与备选），所以两种都要认；而同一批日志里
// 还有一串**看起来像但完全正常**的行（保活、握手完成、重载），它们一旦被误认，
// 就会把一个健康中继记进 10 分钟失败记忆，等于白白少一个候选。
func TestOpenVPNDedLineDetector(t *testing.T) {
	dead := map[string]string{
		"[mihomo] [OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m13s":   "openvpn-exit",
		"[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m59s": "openvpn-exit~1",
		"[mihomo] [OpenVPN](openvpn-exit~2) ping-restart timeout: no packet received for 45s":   "openvpn-exit~2",
	}
	for line, want := range dead {
		got, ok := openvpnDeadExitName(line)
		if !ok {
			t.Errorf("这句是出口死了，必须认出来：%q", line)
			continue
		}
		if got != want {
			t.Errorf("出口名解析错了：%q → %q，期望 %q", line, got, want)
		}
	}

	healthy := []string{
		"[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle",
		"[mihomo] [OpenVPN](openvpn-exit) handshake complete: prefixes=[10.211.1.61/32]",
		"[mihomo] Closing outdated proxy [openvpn-exit~2]",
		"[mihomo] [WG](warp-base) peer(bmXO…fgyo) - Sending keepalive packet",
		"OpenVPN 出口：中继 jp-118.240.250.95-1343 预热通过（第 1 个候选先到）",
		"",
	}
	for _, line := range healthy {
		if name, ok := openvpnDeadExitName(line); ok {
			t.Errorf("这句是正常日志，不能算出口死了（解析成 %q）：%q", name, line)
		}
	}
}

// TestOpenVPNWatchMarksOnce 钉住死亡记忆的口径：同一条出口只记一次、必须对上节点
// 才记、**而且只有「当前在用那条」的死才算这个节点的结论**（0.2.217）。
//
// 0.2.216 真机（2026-12-17 17:4x）里两条**从没被用过**的备选先后空闲超时：
//
//	[出口] 内核自报出口 openvpn-exit~3（节点 kr-59.151.232.87-1195）已停止收包：10m0s 内不再选它
//	[出口] 内核自报出口 openvpn-exit~2（节点 kr-61.75.19.150-34962）已停止收包：10m0s 内不再选它
//	[mihomo] [OpenVPN](openvpn-exit~2) ping-restart timeout: no packet received for 1m45s
//	[mihomo] [OpenVPN](openvpn-exit~2) sent ping packet after 20s idle
//
// 备选不承载流量，1m45s 没收到包只是「闲着」。把它记账 = 自己把候选池掏空
// （下一轮同国候选从 5 个掉到 2 个，其中一条还只拿到 11s 短窗）。
func TestOpenVPNWatchMarksOnce(t *testing.T) {
	var (
		lines  []string
		marked []string
	)
	w := newOpenVPNWatch(
		func(s string) { lines = append(lines, s) },
		func(id string) { marked = append(marked, id) },
	)

	// 还没 bind：只报，不记节点。
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m59s")
	if len(marked) != 0 {
		t.Fatalf("映射还没建立时不该记节点，实际 %v", marked)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "还没对上节点") {
		t.Fatalf("应当报一行「还没对上节点」，实际 %v", lines)
	}

	// 建映射：openvpn-exit → nodeA（首选 = 当前在用），openvpn-exit~1 → nodeB（备选）。
	cands := &nativeEgressCandidates{NodeIDs: []string{"nodeA", "nodeB"}}
	w.bind(cands)
	if name, ok := cands.AltName(0); !ok || name != subout.OpenVPNEgressName {
		t.Fatalf("候选 0 的出口名不对：%q", name)
	}

	// ① 备选（不在用）空闲超时：只报一行，**不记账**。
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m59s")
	if len(marked) != 0 {
		t.Fatalf("没用过的备选超时不该记失败记忆，实际 %v", marked)
	}
	if last := lines[len(lines)-1]; !strings.Contains(last, "空闲超时") || !strings.Contains(last, "从没被用过") {
		t.Errorf("要说清「备选闲着」而不是「节点死了」，实际 %q", last)
	}
	// 同一条再来一次：连日志都不该刷。
	n := len(lines)
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 2m05s")
	if len(lines) != n {
		t.Errorf("同一条备选只该报一次，实际 %v", lines[n:])
	}

	// ② 在用那条（首选）死了：照旧记账，且说清后果。
	w.observe("[mihomo] [OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m13s")
	if len(marked) != 1 || marked[0] != "nodeA" {
		t.Fatalf("在用的出口死了应记 nodeA，实际 %v", marked)
	}
	if last := lines[len(lines)-1]; !strings.Contains(last, "nodeA") || !strings.Contains(last, "不再选它") {
		t.Errorf("记录时要说清是哪个节点、后果是什么，实际 %q", last)
	}

	// ③ 出口组切到备选之后，它的死就变成「在用的那条」→ 记账。
	w.setActiveFn(func() string { return "openvpn-exit~1" })
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m20s")
	if len(marked) != 2 || marked[1] != "nodeB" {
		t.Fatalf("切过去之后 exit~1 死了应记 nodeB，实际 %v", marked)
	}

	// 正常日志不该产生任何记录。
	before := len(marked)
	w.observe("[mihomo] [OpenVPN](openvpn-exit) sent ping packet after 20s idle")
	if len(marked) != before {
		t.Errorf("保活日志不该记失败，实际 %v", marked)
	}
}

// TestOpenvpnDeathIsNodeVerdict 是上面那条规则的纯函数形态（0.2.217）。
func TestOpenvpnDeathIsNodeVerdict(t *testing.T) {
	for _, c := range []struct {
		dead, active string
		want         bool
	}{
		{"openvpn-exit", "openvpn-exit", true},    // 在用那条死了 = 节点的结论
		{"openvpn-exit~2", "openvpn-exit", false}, // 备选闲着 = 不是
		{"openvpn-exit", "openvpn-exit~2", false}, // 切走之后原来的首选变成备选
		{"openvpn-exit", "", true},                // 不知道在用哪条：保持旧行为，宁可多记
		{"", "openvpn-exit", false},               // 解不出名字：不记
	} {
		if got := openvpnDeathIsNodeVerdict(c.dead, c.active); got != c.want {
			t.Errorf("dead=%q active=%q 应为 %v，实际 %v", c.dead, c.active, c.want, got)
		}
	}
}

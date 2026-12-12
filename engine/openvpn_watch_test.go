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
// 才记、对不上节点时只报不记（不能因为映射没建立就误删候选）。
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

	// 建映射：openvpn-exit → nodeA，openvpn-exit~1 → nodeB。
	cands := &nativeEgressCandidates{NodeIDs: []string{"nodeA", "nodeB"}}
	w.bind(cands)
	if name, ok := cands.AltName(0); !ok || name != subout.OpenVPNEgressName {
		t.Fatalf("候选 0 的出口名不对：%q", name)
	}

	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m59s")
	// 同一条再来一次：不能重复记（否则日志和失败记忆都会被刷屏）。
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 2m05s")
	if len(marked) != 1 || marked[0] != "nodeB" {
		t.Fatalf("应当只记一次 nodeB，实际 %v", marked)
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "nodeB") || !strings.Contains(last, "不再选它") {
		t.Errorf("记录时要说清是哪个节点、后果是什么，实际 %q", last)
	}

	// 首选出口死掉 → 记 nodeA。
	w.observe("[mihomo] [OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m13s")
	if len(marked) != 2 || marked[1] != "nodeA" {
		t.Fatalf("首选出口死了应记 nodeA，实际 %v", marked)
	}

	// 正常日志不该产生任何记录。
	before := len(marked)
	w.observe("[mihomo] [OpenVPN](openvpn-exit) sent ping packet after 20s idle")
	if len(marked) != before {
		t.Errorf("保活日志不该记失败，实际 %v", marked)
	}
}

package engine

import (
	"testing"
)

// fakeCands 造一组「出口名 → 节点」的候选，用来钉住选的顺序。
func fakeCands(ids ...string) *nativeEgressCandidates {
	c := &nativeEgressCandidates{NodeIDs: ids}
	return c
}

// TestPickNextEgressSkipsDeadAndSelf 是 0.2.165 的**行为合同**。
//
// 真机 0.2.164 原文（用户对着一条死链路 1 分 17 秒）：
//
//	[出口] 内核自报出口 openvpn-exit~2（节点 kr-125.131.224.62-1771）已停止收包：10m0s 内不再选它
//	[mihomo] [OpenVPN](openvpn-exit~2) ping-restart timeout: no packet received for 1m17s
//	[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle   ← 这条还活着，却没在用
//
// 所以：死掉哪条就跳过哪条，优先取候选顺序里第一个还活着的。
func TestPickNextEgressSkipsDeadAndSelf(t *testing.T) {
	cands := fakeCands("kr-a", "kr-b", "kr-c")

	// 第三个（openvpn-exit~2）死了 → 应该切到第一个还活着、不是自己的候选。
	if got := pickNextEgress(cands, nil, "openvpn-exit~2"); got != "openvpn-exit" {
		t.Fatalf("从 ~2 切走应回到首选，实际 %q", got)
	}
	// 首选死了 → 换到 ~1（不是跳过全部去挑别的）。
	if got := pickNextEgress(cands, nil, "openvpn-exit"); got != "openvpn-exit~1" {
		t.Fatalf("从首选切走应到 ~1，实际 %q", got)
	}
	// 中间那条死了 → 仍取第一个（首选）活着的那条。
	if got := pickNextEgress(cands, nil, "openvpn-exit~1"); got != "openvpn-exit" {
		t.Fatalf("从 ~1 切走应回到首选，实际 %q", got)
	}
}

// TestPickNextEgressAvoidsAlreadyDead 守「别把用户切到另一条也死了的出口」。
//
// 三条候选里死两条时，唯一正确的是那条还活着的；全死时必须返回空（由调用方
// 报「没有可切的」），而不是随便挑一条把用户搬过去再死一次。
func TestPickNextEgressAvoidsAlreadyDead(t *testing.T) {
	cands := fakeCands("kr-a", "kr-b", "kr-c")
	dead := map[string]bool{"openvpn-exit": true, "openvpn-exit~1": true}

	if got := pickNextEgress(cands, dead, "openvpn-exit~1"); got != "openvpn-exit~2" {
		t.Fatalf("应切到唯一还活着的 ~2，实际 %q", got)
	}
	allDead := map[string]bool{
		"openvpn-exit": true, "openvpn-exit~1": true, "openvpn-exit~2": true,
	}
	if got := pickNextEgress(cands, allDead, "openvpn-exit~2"); got != "" {
		t.Fatalf("全死了应返回空（不能把用户搬到另一条死链上），实际 %q", got)
	}
}

// TestPickNextEgressDegenerate 守边界：没有候选就返回空，不许 panic。
func TestPickNextEgressDegenerate(t *testing.T) {
	if got := pickNextEgress(nil, nil, "openvpn-exit"); got != "" {
		t.Fatalf("nil 候选应返回空，实际 %q", got)
	}
	if got := pickNextEgress(&nativeEgressCandidates{}, nil, "openvpn-exit"); got != "" {
		t.Fatalf("空候选应返回空，实际 %q", got)
	}
	// 只有一条候选、而它就是死的：没有可切的。
	if got := pickNextEgress(fakeCands("kr-a"), nil, "openvpn-exit"); got != "" {
		t.Fatalf("唯一候选就是自己时不该返回它，实际 %q", got)
	}
}

// TestOpenVPNWatchSwitchesOnce 钉住「只切一次」。
//
// 出口一条条死掉时，如果每条都触发切换，最后会把仅剩的好出口也折腾死；
// 真机上 3 条候选里通常只有 1 条能真正转发，所以要珍惜它。
func TestOpenVPNWatchSwitchesOnce(t *testing.T) {
	var calls []string
	w := newOpenVPNWatch(func(string) {}, func(string) {})
	w.bind(fakeCands("kr-a", "kr-b"))
	w.setSwitch(1080, func(deadName string) { calls = append(calls, deadName) })

	// **在用的那条死了才切**（0.2.217）：出口组初始指向首选 openvpn-exit。
	dead := "[mihomo] [OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m17s"
	w.observe(dead)
	// 备选随后也超时（它没在用，只报不记）：shouldSwitch 也已用掉，不该再切。
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 40s")

	if len(calls) != 1 {
		t.Fatalf("切换应只发生一次，实际 %d 次：%v", len(calls), calls)
	}
	// 回调收到的是「死掉的那条」，而它必须是在用的首选 —— 备选超时不再触发切换。
	if calls[0] != "openvpn-exit" {
		t.Fatalf("切换应由「在用的那条」触发，实际 %q", calls[0])
	}
}

// TestOpenVPNWatchNoSwitchBeforeKernel 守「内核还没起来就不切」。
//
// setSwitch 之前 apiPort=0：此时 observe 依然要记失败记忆（那是 0.2.160 的职责），
// 但**不能**去调切换 —— 没有 REST 端口，切也切不动。
func TestOpenVPNWatchNoSwitchBeforeKernel(t *testing.T) {
	marked := 0
	calls := 0
	w := newOpenVPNWatch(func(string) {}, func(string) { marked++ })
	w.bind(fakeCands("kr-a"))
	w.setSwitch(0, func(string) { calls++ })

	w.observe("[mihomo] [OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m17s")

	if marked != 1 {
		t.Fatalf("失败记忆仍要落（这是 0.2.160 的职责），实际 mark 了 %d 次", marked)
	}
	if calls != 0 {
		t.Fatalf("内核未就绪（apiPort=0）时不该尝试切换，实际 %d 次", calls)
	}
}

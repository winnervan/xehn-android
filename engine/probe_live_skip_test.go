package engine

import "testing"

// 0.2.191：测速不许碰「当前出口」。
//
// 判据来自 2026-12-14 17:5x 那份 vpn.log：测速对出口组三条候选各握了一次手，
// 三条随后全部 EOF / ping-restart 被判死。这个用例只锁纯函数的口径 ——
// 顺序保持、不丢非出口节点、全被跳过时不炸。
func TestProbeSkipLiveIDs(t *testing.T) {
	live := map[string]bool{"jp-live": true, "kr-live": true}
	isLive := func(id string) bool { return live[id] }

	keep, skipped := probeSkipLiveIDs([]string{"us-a", "jp-live", "us-b", "kr-live"}, isLive)
	if len(keep) != 2 || keep[0] != "us-a" || keep[1] != "us-b" {
		t.Fatalf("非出口节点必须保持原顺序：%v", keep)
	}
	if len(skipped) != 2 || skipped[0] != "jp-live" || skipped[1] != "kr-live" {
		t.Fatalf("出口节点必须被摘掉：%v", skipped)
	}

	// 一个都不在用：名单原样返回，skipped 为空。
	keep, skipped = probeSkipLiveIDs([]string{"us-a", "us-b"}, isLive)
	if len(keep) != 2 || keep[0] != "us-a" || keep[1] != "us-b" {
		t.Fatalf("没有出口节点时不该动名单：%v", keep)
	}
	if len(skipped) != 0 {
		t.Fatalf("没有出口节点时 skipped 必须为空：%v", skipped)
	}

	// 全都在用（用户只测当前出口）：keep 必须非 nil 且为空，调用方据此打
	// 「本轮没有可测的节点」而不是「测速失败」。
	keep, skipped = probeSkipLiveIDs([]string{"jp-live"}, isLive)
	if keep == nil {
		t.Fatal("keep 不该是 nil：调用方会把它当「没拿到名单」")
	}
	if len(keep) != 0 || len(skipped) != 1 {
		t.Fatalf("全在用时应全跳过：keep=%v skipped=%v", keep, skipped)
	}

	// 空输入不 panic。
	if keep, skipped = probeSkipLiveIDs(nil, isLive); len(keep) != 0 || len(skipped) != 0 {
		t.Fatalf("空输入应返回空：keep=%v skipped=%v", keep, skipped)
	}
}

// 2026-12-27：断开后「当前出口不测」守卫必须复位。
//
// 真机发现：订阅模式 + OpenVPN 出口断开后 openvpnIDs 没有清，上一轮用过的
// 出口节点被永久拦截；界面还把「预检跳过」渲染成「引擎忙或调用失败」。
// 这里锁住：clearOpenVPNExit 只清 openvpnIDs，连接中保护（跳过在用出口）
// 不变，断开后该节点恢复可测。
func TestClearOpenVPNExitGuard(t *testing.T) {
	b := &warpBackend{}
	b.SetOpenVPNExit(true, []string{"jp-live"}, "JP家宽01", "JP")

	// 连接中：当前出口必须被判为在用、测速必须被跳过（保护不能回退）。
	if !b.isCurrentEgress("jp-live") {
		t.Fatal("设置出口后，当前出口必须被判为在用")
	}
	if _, skipped := probeSkipLiveIDs([]string{"jp-live"}, b.isCurrentEgress); len(skipped) != 1 {
		t.Fatal("连接中测当前出口必须被跳过")
	}

	b.clearOpenVPNExit()

	// 断开后：守卫复位，节点恢复可测。
	if b.isCurrentEgress("jp-live") {
		t.Fatal("断开后守卫必须复位：当前出口不再被判为在用")
	}
	keep, skipped := probeSkipLiveIDs([]string{"jp-live"}, b.isCurrentEgress)
	if len(keep) != 1 || len(skipped) != 0 {
		t.Fatalf("断开后当前出口必须可测：keep=%v skipped=%v", keep, skipped)
	}
	// 只清守卫：用户选择保留，下次连接 Kotlin 会重新 SetOpenVPNExit 写回。
	if !b.openvpnWanted || b.openvpnLabel != "JP家宽01" || b.openvpnCountry != "JP" {
		t.Fatal("clearOpenVPNExit 不该动 openvpnWanted/Label/Country")
	}
}

// Engine.Disconnect 是守卫复位的调用点：idle 时 Disconnect 会提前返回，
// 清除必须发生在提前返回之前，否则「断开时本就 idle」会漏清。
func TestDisconnectClearsCurrentExitGuard(t *testing.T) {
	e := NewEngine(t.TempDir())
	wb := &warpBackend{}
	e.setBackend(wb)
	wb.SetOpenVPNExit(true, []string{"jp-live"}, "JP家宽01", "JP")

	if err := e.Disconnect(); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if wb.isCurrentEgress("jp-live") {
		t.Fatal("Disconnect 必须清掉当前出口守卫（idle 提前返回也照清）")
	}
	if keep, skipped := probeSkipLiveIDs([]string{"jp-live"}, wb.isCurrentEgress); len(keep) != 1 || len(skipped) != 0 {
		t.Fatalf("断开后测当前节点不应被跳过：keep=%v skipped=%v", keep, skipped)
	}
}

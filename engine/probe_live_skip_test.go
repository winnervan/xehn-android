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

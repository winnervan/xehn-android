package warp

import "testing"

// TestClassDowngradeBlocked 钉住「家宽标记不许被降级」（0.2.190）。
//
// 必读 §8 的老账：家宽白名单持久化（家宽 > 未知 > 机房，classRankOf 不许降级，
// heuristicClass 不许猜家宽）。用户的硬性取舍是「出口必须是家宽」——
// 一旦某个数据源这一轮把同一台机器判成机房，家宽标记就永久丢了。
func TestClassDowngradeBlocked(t *testing.T) {
	// 强证据的家宽：不许被这一轮的机房/未知覆盖。
	for _, neu := range []string{"datacenter", "", "unknown"} {
		if !classDowngradeBlocked("residential", "asn", neu) {
			t.Errorf("家宽（强证据）被降级成 %q 时应当拦住", neu)
		}
		if !classDowngradeBlocked("residential", "", neu) {
			t.Errorf("家宽（来源缺失但非启发式）被降级成 %q 时应当拦住", neu)
		}
	}
	// 启发式判出的家宽不作数，允许被覆盖。
	if classDowngradeBlocked("residential", "heur", "datacenter") {
		t.Fatal("启发式家宽不该受保护")
	}
	// 升级/平级一律放行。
	for _, c := range []struct{ old, src, neu string }{
		{"unknown", "heur-none", "residential"},
		{"datacenter", "asn", "residential"},
		{"residential", "asn", "residential"},
		{"datacenter", "asn", "unknown"},
	} {
		if classDowngradeBlocked(c.old, c.src, c.neu) {
			t.Errorf("%s(%s) → %s 不该被拦", c.old, c.src, c.neu)
		}
	}
}

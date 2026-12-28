package warp

import "testing"

// 0.2.230：「连接先试上次成功的端点」。
//
// 候选顺序就是试检顺序（dialWGTunnel 按 candidates 的次序逐个握手），所以
// 「Prefer 排在最前」= 缓存命中的端点先被试。这里同时给出 PreferList 与
// KnownBps（有历史速度更快的历史端点），确认它们都不会把 Prefer 挤下去。
func TestPreferEndpointIsTriedFirst(t *testing.T) {
	prefer := "8.35.211.62:2408"
	list, err := candidates(Options{
		Proto:      "awg",
		Ports:      []int{2408},
		Prefer:     prefer,
		PreferList: []string{"162.159.193.10:2408", "8.6.112.93:2408"},
		KnownBps: map[string]int64{
			"162.159.193.10:2408": 5_000_000,
			"8.6.112.93:2408":     4_000_000,
		},
	})
	if err != nil {
		t.Fatalf("candidates err: %v", err)
	}
	if len(list) == 0 || list[0].String() != "8.35.211.62" {
		t.Fatalf("上次成功的端点应排在候选第一位，实际 %v", list)
	}
	// 命中缓存的端点本身也要在列表里（不能因为 Prefer 就不当候选）。
	found := false
	for _, a := range list {
		if a.String() == "8.35.211.62" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Prefer 端点不在候选里：%v", list)
	}
}

// 「先试它」的端口顺序同样要跟着 Prefer 走：上次成功用 2408，那 2408 要在
// 端口顺序的第一位（否则同一 IP 会先拿别的端口去试）。
func TestPreferPortIsFirst(t *testing.T) {
	got := preferPortFirst([]int{500, 1701, 2408, 4500}, "8.35.211.62:2408")
	if len(got) != 4 || got[0] != 2408 {
		t.Fatalf("上次成功端口的 2408 应排第一位，实际 %v", got)
	}
	// 没有缓存时保持原顺序。
	same := preferPortFirst([]int{500, 1701, 2408, 4500}, "")
	for i, p := range []int{500, 1701, 2408, 4500} {
		if same[i] != p {
			t.Fatalf("没有缓存时端口顺序应保持原样，实际 %v", same)
		}
	}
}

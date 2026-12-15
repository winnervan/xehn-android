package engine

import (
	"os"
	"strings"
	"testing"
)

// TestRelayRankSortAndMinGain 钉住 0.2.203 的「按实测速度挑一条」判据。
//
// 背景（真机 0.2.201，四轮全部是点选的先输、备选中继跑赢）：
//
//	第1轮 第3个先到 → 226 KB/s
//	第2轮 第3个先到 → 169 KB/s
//	第3轮 第3个先到 → 281 KB/s
//	第4轮 第2个先到 → 2600 KB/s
//
// 差了一个数量级，「谁先握上手就用谁」等于把速度交给运气。用户已确认
// 「连接时间多几秒可以接受」，所以改成收集 + 各量一小段 + 挑最快。
//
// 这里只测两件纯逻辑：① 按 bps 降序且同分保持「先到」次序；② 不够倍数就不换。
func TestRelayRankSortAndMinGain(t *testing.T) {
	type cand struct {
		name string
		bps  int64
	}
	rank := func(in []cand) []cand {
		out := append([]cand(nil), in...)
		// 与 rankWarmedRelays 同一套：稳定降序。
		for i := 1; i < len(out); i++ {
			for j := i; j > 0 && out[j].bps > out[j-1].bps; j-- {
				out[j], out[j-1] = out[j-1], out[j]
			}
		}
		return out
	}

	// ① 慢的那条先到（这就是真机里的常态）：必须被换掉。
	got := rank([]cand{{"slow", 169 * 1024}, {"fast", 2600 * 1024}})
	if got[0].name != "fast" {
		t.Fatalf("排序后第一名应是 fastest，拿到 %q", got[0].name)
	}

	// ② 同分不换：稳定排序必须保住「先到」的那条。
	got = rank([]cand{{"first", 300 * 1024}, {"second", 300 * 1024}})
	if got[0].name != "first" {
		t.Fatalf("同分时应保持先到的在前，拿到 %q", got[0].name)
	}

	// ③ 最小倍数：不到 1.5 倍不值得为它多切一次组。
	cases := []struct {
		first, best int64
		wantSwitch  bool
	}{
		{300 * 1024, 320 * 1024, false}, // 1.07x 噪声
		{300 * 1024, 440 * 1024, false}, // 1.47x 还是噪声
		{300 * 1024, 460 * 1024, true},  // 1.53x 可信
		{226 * 1024, 2600 * 1024, true}, // 真机那种数量级差
	}
	for _, c := range cases {
		switchFlag := float64(c.best) >= float64(c.first)*nativeRelayRankMinGain
		if switchFlag != c.wantSwitch {
			t.Fatalf("%d → %d：期望换=%v，判据给的是 %v（阈值 %g）",
				c.first/1024, c.best/1024, c.wantSwitch, switchFlag, nativeRelayRankMinGain)
		}
	}

	// ④ 参数本身要合理：收集窗口与单条量速都必须远小于预热窗，
	//    否则「多花几秒」会变成「多花几十秒」。
	if nativeRelayRankCollectWindow >= nativeOpenVPNWarmupWindow/2 {
		t.Fatalf("收集窗口 %s 太长：预热窗才 %s", nativeRelayRankCollectWindow, nativeOpenVPNWarmupWindow)
	}
	if nativeRelayRankBudget >= nativeRelayRankCollectWindow*2 {
		t.Fatalf("单条量速 %s 相对收集窗口 %s 太长", nativeRelayRankBudget, nativeRelayRankCollectWindow)
	}
	if nativeRelayRankMax < 2 {
		t.Fatalf("nativeRelayRankMax=%d：少于 2 条就没有「挑」这回事", nativeRelayRankMax)
	}
}

// TestRelayRankIsWiredIntoWinnerPath 源码级断言：预热循环必须把通过的候选攒进
// passed 并交给 rankWarmedRelays，而不是一旦通过就 return。
//
// 这条防的是「某次回退把 0.2.203 改动整个吃掉」—— 那种回退不会让任何用例变红，
// 只会让速度悄悄退回「谁先到用谁」。
func TestRelayRankIsWiredIntoWinnerPath(t *testing.T) {
	b, err := readFileForTest("egress_native_openvpn_connect.go")
	if err != nil {
		t.Fatalf("读源码失败: %v", err)
	}
	for _, want := range []string{
		"passed = append(passed, r)",
		"b.rankWarmedRelays(ctx, apiPort, mixedPort, passed, report)",
		"nativeRelayRankCollectWindow",
	} {
		if !strings.Contains(b, want) {
			t.Fatalf("预热选点没有接上 0.2.203 的排名逻辑：缺 %q", want)
		}
	}
	// 旧写法（通过即返回）必须已经不在了。
	if strings.Contains(b, "预热通过（第 %d 个候选先到）\")\n\t\t\t// 让出口组指向这个赢家") {
		t.Fatal("还是「谁先到就用谁」的旧写法")
	}
}

func readFileForTest(name string) (string, error) {
	b, err := os.ReadFile(name)
	return string(b), err
}

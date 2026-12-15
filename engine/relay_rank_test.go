package engine

import (
	"os"
	"strings"
	"testing"
	"time"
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

// TestRelayRankBudgetCoversProbeStages 钉住 0.2.204 修的那个算术错误。
//
// 0.2.203 给的排行预算是 2.5s，而 warp 的量速函数固定 800ms 预热 + 2s 采样，
// 两段加起来就 2.8s —— 预算比它们还小，于是每条候选都在「预热刚结束、采样刚
// 开始」时被 deadline 掐掉。真机 0.2.203 第 3 轮原文（两条候选同一个死法）：
//
//	OpenVPN 出口：预热通过 2 条，按实测速度挑一条（每条量 2.5s，多花几秒）
//	OpenVPN 出口：候选 1/2 jp-219.104.134.176-26080 量不出速度（测速被取消），跳过
//	OpenVPN 出口：候选 2/2 jp-116.91.131.186-4528 量不出速度（测速被取消），跳过
//	并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
//	mixed-port 复核通过：中继 jp-219.104.134.176-26080 其实在转发（delay 接口误判）
//
// 不但没挑成，两条健康中继还被记进失败记忆。这条用例保证预算永远大于
// 「预热 + 采样 + 建连余量」，同一类错误不会再出现。
func TestRelayRankBudgetCoversProbeStages(t *testing.T) {
	// 建连余量：出口已经预热过，真机实测约 200ms；留 700ms。
	const connectSlack = 700 * time.Millisecond
	// ① 按本版用的调短参数算。
	need := nativeRelayRankWarmup + nativeRelayRankWindow + connectSlack
	// ② 再加一条更保守的下界：万一哪天又换回 warp 的通用默认
	//    （800ms 预热 + 2s 采样），预算也必须够，否则同样的 bug 会重演。
	if generic := 800*time.Millisecond + 2*time.Second + connectSlack; generic > need {
		need = generic
	}
	if nativeRelayRankBudget <= need {
		t.Fatalf("排行预算 %s 不够：预热 %s + 采样 %s + 建连余量 %s = %s，"+
			"预算必须严格大于它，否则每条候选都会报「测速被取消」",
			nativeRelayRankBudget, nativeRelayRankWarmup, nativeRelayRankWindow,
			connectSlack, need)
	}
	if nativeRelayRankWarmup <= 0 || nativeRelayRankWindow <= 0 {
		t.Fatalf("预热/采样窗必须为正：%s / %s", nativeRelayRankWarmup, nativeRelayRankWindow)
	}
}

// TestRelayRankDoesNotBlameRelayForOwnCancel 钉住「引擎自己取消的量速不许记失败记忆」。
//
// 失败记忆会让节点在接下来 10 分钟排到后面、只给 8s 短预热窗 —— 把一条健康中继
// 判刑。而「测速被取消」只可能来自我们给的预算或上下文，跟中继无关。
func TestRelayRankDoesNotBlameRelayForOwnCancel(t *testing.T) {
	for _, why := range []string{
		"测速被取消",
		"测速被取消（budget 用尽）",
	} {
		if !relayRankSelfCancelled(why) {
			t.Fatalf("%q 应被认成「引擎自己取消」，不该记失败记忆", why)
		}
	}
	// 真的没数据必须照旧记失败：这是「握手成功但不转发」，要记住（0.2.160）。
	for _, why := range []string{
		"没有收到数据（EOF）",
		"首字节超时（等待 5s+2s）",
		"所有测速流都没拿到数据",
	} {
		if relayRankSelfCancelled(why) {
			t.Fatalf("%q 不该被认成自带取消：它说明这条中继确实没在转发", why)
		}
	}
}

// TestFrontSpeedFloorRejectsSawtoothEndpoints 钉住 0.2.206 提高的前置速度地板。
//
// 整条链的速度上限就是前置（出口中继跑在前置里面）。真机 0.2.205 日志（21:0x）
// 同一个端点池里测出过 2287 KB/s，可引擎接受了第一个「达标」的慢端点：
//
//	8.6.112.122:2408 上游实测 ≈416 KB/s，达标      ← 只比旧地板 400 KB/s 高一点
//	[selfcheck] egress=384KB/s tunnel=193KB/s verdict=forward_slow
//
// 这一条把「那些实测值必须低于地板、并把 2287 那种必须高于地板」钉下来 ——
// 否则下次有人把地板调回去，谁也不会注意到。
func TestFrontSpeedFloorRejectsSawtoothEndpoints(t *testing.T) {
	// 真机 0.2.205 里被当成「达标」接受、随后把整轮钉死的四个读数（KB/s）。
	for _, slow := range []int64{416, 515, 673, 728} {
		if got := slow * 1024; got >= nativeFrontMinSpeedBps {
			t.Fatalf("真机里的慢端点 %d KB/s 仍然 >= 地板 %d KB/s：它会被当成终点，"+
				"整轮被钉死在这个速度上", slow, nativeFrontMinSpeedBps/1024)
		}
	}
	// 同一个池子里确实测出过这些值，地板不能高到把它们也拒了。
	for _, fast := range []int64{880, 1284, 2287} {
		if got := fast * 1024; got < nativeFrontMinSpeedBps {
			t.Fatalf("好端点 %d KB/s 低于地板 %d KB/s：会白扫一遍再回退", fast, nativeFrontMinSpeedBps/1024)
		}
	}
	// 至少要比 1 个候选测得多余量；0 会让「挑最快的」永远走不到。
	if nativeFrontSpeedTries < 2 {
		t.Fatalf("nativeFrontSpeedTries=%d：少于 2 就没得比", nativeFrontSpeedTries)
	}
	// 提高地板是**安全的**，前提是 warp.Dial 保留「全都不达标就回退到最快那个」。
	// 没有那条回退，提高地板等于让用户连不上。
	src, err := readFileForTest("warp/session.go")
	if err != nil {
		t.Fatalf("读 warp/session.go 失败: %v", err)
	}
	if !strings.Contains(src, "没有端点达到") || !strings.Contains(src, "改用最快的") {
		t.Fatal("warp.Dial 的「全都不达标 → 回退到最快的那个」兜底不见了：" +
			"没有它，提高速度地板会让用户直接连不上")
	}
}

// TestPlainWARPFallbackParams 钉住降级路径的两个参数（0.2.208）。
//
// 真机 0.2.207：降级触发 5 次、5 次全败，每次 `没有可用端点：116 次尝试都没握手
// 成功`（116 = 29 端点 × 4 端口），而同一时刻前置心跳 2/2、4/4 通 —— 不是网络问题。
// 预扫描 `本轮从最快的 8.6.112.195:2408（≈11833 KB/s）开始` 证明它自己建 WARP
// 会话测速是通的，紧接着 fd 隧道握手却全败；而 session.go 早就写着「同一账号私钥
// 同时存在两条活跃 WG 设备会互相竞争对端会话」。
//
// 所以降级这条路必须：① 给旧内核留退场时间；② 预算收紧，失败别把用户晾着；
// ③ 不做端点速度预扫描（少一层会话撞击）。
func TestPlainWARPFallbackParams(t *testing.T) {
	if plainWARPFallbackSettleDelay < time.Second {
		t.Fatalf("降级前只等 %s：subout.Stop() 是异步的，太短等于没等",
			plainWARPFallbackSettleDelay)
	}
	if plainWARPFallbackSettleDelay > 5*time.Second {
		t.Fatalf("降级前等 %s 太久：这是失败路径，用户已经在等了",
			plainWARPFallbackSettleDelay)
	}
	if plainWARPFallbackBudget <= 0 || plainWARPFallbackBudget > 30*time.Second {
		t.Fatalf("降级预算 %s 不合理：失败路径不该配 60s 满额", plainWARPFallbackBudget)
	}
	// 正常纯 WARP 路径的预算必须仍比降级宽 —— 别把正常连接的预算一起改小。
	src, err := readFileForTest("warpbackend.go")
	if err != nil {
		t.Fatalf("读 warpbackend.go 失败: %v", err)
	}
	if !strings.Contains(src, "60*time.Second, 400_000)") {
		t.Fatal("正常纯 WARP 路径的 (60s, 400KB/s) 参数不见了：降级参数不该影响正常连接")
	}
	if !strings.Contains(src, "plainWARPFallbackBudget, 0)") {
		t.Fatal("降级路径没有关掉端点速度预扫描（minSpeedBps 应为 0）")
	}
}

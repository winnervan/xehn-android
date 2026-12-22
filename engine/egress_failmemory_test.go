package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestFreshOpenVPNIDsKeepsCandidates 是 0.2.162 的**行为合同**，两条一起守：
//
//	① 失败过的候选**不许被删**（可以垫后，不能消失）——
//	   用户可能刚切到一个整体抖动的国家，删候选就等于「再点一次连接」没东西可试；
//	② 失败过的候选**必须垫到最后**，且报告里说清「窗口会缩短」——
//	   0.2.160 的真机失败轮（3 中继 31.6s / 2 中继 38.4s）正是同一批死中继
//	   按原顺序被重放了一遍。
//
// 以前「全都失败过」会整体清空记忆再原样返回，等于上一轮的失败一条都没学到。
// 谁要是把清空记忆那个分支加回来，这条用例立刻红。
func TestFreshOpenVPNIDsKeepsCandidates(t *testing.T) {
	now := time.Now()
	b := &warpBackend{}
	b.mu.Lock()
	b.ovpnFailed = map[string]time.Time{
		"kr-dead-1": now,
		"kr-dead-2": now,
	}
	b.mu.Unlock()

	var lines []string
	report := func(s string) { lines = append(lines, s) }

	ids := []string{"kr-dead-1", "kr-ok-1", "kr-dead-2", "kr-ok-2"}
	got := b.freshOpenVPNIDs(ids, report)

	if len(got) != len(ids) {
		t.Fatalf("候选数不该变：来 %d 个，回 %d 个（%v）", len(ids), len(got), got)
	}
	if got[0] != "kr-ok-1" || got[1] != "kr-ok-2" {
		t.Fatalf("新鲜的候选必须排前面，实际 %v", got)
	}
	if got[2] != "kr-dead-1" || got[3] != "kr-dead-2" {
		t.Fatalf("失败过的候选必须垫后（且保持原相对顺序），实际 %v", got)
	}
	// 记忆不许被清空：清掉就等于下一轮又从头重放。
	b.mu.Lock()
	left := len(b.ovpnFailed)
	b.mu.Unlock()
	if left != 2 {
		t.Fatalf("失败记忆不该被清空，还剩 %d 条", left)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "垫到最后") {
		t.Fatalf("报告里要说清垫后这件事，实际 %v", lines)
	}
}

// TestFreshOpenVPNIDsAllFailedKeepsOrder 守「全都失败过」这条边界。
//
// 此时没有新鲜候选可以提上来，顺序只能沿用旧顺序（排序本身没有信息量），
// 但两条底线不能破：候选一个都不许少，记忆一条都不许清 —— 提速靠的是
// nativeOpenVPNWarmupWindowDead 缩短窗口，不是靠把候选扔掉重来。
func TestFreshOpenVPNIDsAllFailedKeepsOrder(t *testing.T) {
	now := time.Now()
	b := &warpBackend{}
	b.mu.Lock()
	b.ovpnFailed = map[string]time.Time{
		"kr-a": now,
		"kr-b": now,
		"kr-c": now,
	}
	b.mu.Unlock()

	var lines []string
	got := b.freshOpenVPNIDs([]string{"kr-a", "kr-b", "kr-c"},
		func(s string) { lines = append(lines, s) })

	if len(got) != 3 || got[0] != "kr-a" || got[1] != "kr-b" || got[2] != "kr-c" {
		t.Fatalf("全失败时应保持旧顺序，实际 %v", got)
	}
	b.mu.Lock()
	left := len(b.ovpnFailed)
	b.mu.Unlock()
	if left != 3 {
		t.Fatalf("全失败也不许清空记忆，还剩 %d 条", left)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "短窗") {
		t.Fatalf("报告里要说明用的是短窗，实际 %v", lines)
	}
}

// TestFreshOpenVPNIDsWipesAfterThreeRounds 是 0.2.173 的**行为合同**。
//
// 0.2.162 的「全失败也保候选 + 8s 短窗」效果好，但真机 0.2.172 暴露了副作用：
// **每一轮都是全失败**，于是每一轮都只给 8s。日志原文（连续三轮、九次预热全灭，
// 而前置心跳一直 163–185ms 正常）：
//
//	[tunnel] 全部 3 个候选都在 10m0s 内失败过：不丢候选，按旧顺序试但预热窗口缩到 8s
//
// 短窗永远撞不上「前置刚好抖过去」的那一下。所以每连续 3 轮全灭就清一次记忆、
// 给一轮满窗。
func TestFreshOpenVPNIDsWipesAfterThreeRounds(t *testing.T) {
	now := time.Now()
	b := &warpBackend{}
	ids := []string{"kr-a", "kr-b"}

	refill := func() {
		b.mu.Lock()
		b.ovpnFailed = map[string]time.Time{"kr-a": now, "kr-b": now}
		b.mu.Unlock()
	}

	// 前两轮：保持记忆、用短窗。
	for round := 1; round <= 2; round++ {
		refill()
		var lines []string
		got := b.freshOpenVPNIDs(ids, func(s string) { lines = append(lines, s) })
		if len(got) != 2 {
			t.Fatalf("第 %d 轮候选数不该变，实际 %v", round, got)
		}
		b.mu.Lock()
		left := len(b.ovpnFailed)
		b.mu.Unlock()
		if left != 2 {
			t.Fatalf("第 %d 轮不该清记忆（还没到 3 轮），还剩 %d 条", round, left)
		}
		if len(lines) == 0 || !strings.Contains(lines[0], "短窗") {
			t.Fatalf("第 %d 轮应说明用短窗，实际 %v", round, lines)
		}
	}

	// 第三轮：清记忆 + 满窗。
	refill()
	var lines []string
	got := b.freshOpenVPNIDs(ids, func(s string) { lines = append(lines, s) })
	if len(got) != 2 {
		t.Fatalf("清记忆时也不许丢候选，实际 %v", got)
	}
	b.mu.Lock()
	left := len(b.ovpnFailed)
	streak := b.ovpnWipeouts
	b.mu.Unlock()
	if left != 0 {
		t.Fatalf("第 3 轮应清空失败记忆给满窗，还剩 %d 条", left)
	}
	if streak != 0 {
		t.Fatalf("清空后计数应复位，实际 %d", streak)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "满窗") {
		t.Fatalf("第 3 轮应说明改用满窗，实际 %v", lines)
	}
}

// TestFreshOpenVPNIDsResetsStreakOnFreshCandidate 守「一旦出现新鲜候选就复位」。
//
// 否则计数器只增不减，用户切到一批好节点后还会莫名清一次记忆。
func TestFreshOpenVPNIDsResetsStreakOnFreshCandidate(t *testing.T) {
	b := &warpBackend{}
	b.mu.Lock()
	b.ovpnFailed = map[string]time.Time{"kr-a": time.Now()}
	b.ovpnWipeouts = 2 // 差一轮就要清了
	b.mu.Unlock()

	// kr-b 没失败过 → 本轮有新鲜候选 → 计数应复位。
	b.freshOpenVPNIDs([]string{"kr-a", "kr-b"}, func(string) {})

	b.mu.Lock()
	streak := b.ovpnWipeouts
	b.mu.Unlock()
	if streak != 0 {
		t.Fatalf("出现新鲜候选后计数应复位，实际 %d", streak)
	}
}

// TestOpenVPNRecentlyFailedWindow 守「短窗口只给真的刚失败过的节点」。
//
// 这条判据决定并行预热里每个候选拿到 20s 还是 8s：
//
//	TTL 内失败过 → true（短窗，别让它把失败轮再拖满）
//	TTL 外（记过但过期）→ false（给满窗，别冤枉只是上次抖过的节点）
//	从没记过 → false（给满窗，新候选必须有机会自证）
//
// 短窗取 8s 的下限依据在 nativeOpenVPNWarmupWindowDead 的注释里（成功轮最快 6.5s）。
func TestOpenVPNRecentlyFailedWindow(t *testing.T) {
	b := &warpBackend{}
	b.mu.Lock()
	b.ovpnFailed = map[string]time.Time{
		"kr-fresh-fail": time.Now(),
		"kr-old-fail":   time.Now().Add(-openvpnFailTTL - time.Minute),
	}
	b.mu.Unlock()

	if !b.openVPNRecentlyFailed("kr-fresh-fail") {
		t.Fatalf("TTL 内失败过应判 true")
	}
	if b.openVPNRecentlyFailed("kr-old-fail") {
		t.Fatalf("TTL 外不该判 true（否则一个上次抖过的健康节点会被永远给短窗）")
	}
	if b.openVPNRecentlyFailed("kr-never-seen") {
		t.Fatalf("没记过的节点不该判 true")
	}
	if b.openVPNRecentlyFailed("") {
		t.Fatalf("空 id 不该判 true")
	}
	// 短窗必须真的比满窗短，否则这整套判断没有意义。
	if nativeOpenVPNWarmupWindowDead >= nativeOpenVPNWarmupWindow {
		t.Fatalf("短窗 %v 必须小于满窗 %v",
			nativeOpenVPNWarmupWindowDead, nativeOpenVPNWarmupWindow)
	}
}

// TestMixedPortFallbackAfterWipeout 是 0.2.174 的**行为合同**（结构性）。
//
// 真机 0.2.173 同一轮里两组互相矛盾的事实：
//
//	[mihomo] [OpenVPN](openvpn-exit~1) handshake complete: prefixes=[10.211.1.241/32]
//	[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 10s idle
//	OpenVPN 出口：中继 … 未能起来（20s 内… Timeout → http://208.67.222.222/）
//
// **OpenVPN 层握手成功并在发 keepalive，而三条 /proxies/{name}/delay 全超时。**
// 两条路本来就不同：delay 让内核按出口名拨一次；mixed-port 走完整的用户路径
// （出口组 → openvpn 出站 → 前置 → 中继）。前者测不出不代表后者坏。
//
// 这条用例钉住「全灭之后必须还有一条 mixed-port 复核路径」，防止有人
// 以「全灭就该直接失败」为由把它删掉 —— 那会让用户整轮重来。
func TestMixedPortFallbackAfterWipeout(t *testing.T) {
	// 0.2.225：主判据改为行为测试（mixedPortFallbackEligible 组合四条 gate 与
	// 端口/候选前提）。原源码字符串断言保留在末尾作为「接线没被拆掉」的辅助守门。
	cases := []struct {
		name          string
		knowsEvidence bool
		sawHandshake  bool
		delayBroken   bool
		repeatHand    bool
		mixedPort     int
		nodeCount     int
		want          bool
	}{
		{"全灭但见过握手：走 mixed-port 复核", true, true, false, false, 7890, 3, true},
		{"全灭且一条都没握上：不白烧复核", true, false, false, false, 7890, 3, false},
		{"delay 检测报错：仍值得复核", true, false, true, false, 7890, 3, true},
		{"反复重握手：复核没有证据", true, true, false, true, 7890, 3, false},
		{"没有观察口（订阅模式）：保持旧行为", false, false, false, false, 7890, 3, true},
		{"没有 mixed-port：不能复核", true, true, false, false, 0, 3, false},
		{"没有候选出口：不能复核", true, true, false, false, 7890, 0, false},
	}
	for _, c := range cases {
		got := mixedPortFallbackEligible(c.knowsEvidence, c.sawHandshake, c.delayBroken,
			c.repeatHand, c.mixedPort, c.nodeCount)
		if got != c.want {
			t.Errorf("%s：应为 %v，实际 %v", c.name, c.want, got)
		}
	}

	src := readEngineFile(t, "egress_native_openvpn_connect.go")

	// 全灭分支必须调用 mixed-port 复核。
	if !strings.Contains(src, "并行预热全灭：改用 mixed-port 串行复核") {
		t.Error("全灭兜底已被移除：确认那是有意为之")
	}
	if !strings.Contains(src, "warmupNativeViaMixedPort(ctx, mixedPort") {
		t.Error("全灭分支里没有 mixed-port 复核调用：delay 接口一坏就是整轮失败")
	}

	const_i := strings.Index(src, "并行预热全灭")
	tail := src[const_i:]
	if !strings.Contains(tail, "confirmEgressDataPlane") {
		t.Error("mixed-port 预热通过后没有复核数据面：会重犯 0.2.136 那个「预热通过 ≠ 在转发」的错")
	}
	if !strings.Contains(tail, "markNativeEgressReady") {
		t.Error("复核通过后没有 markNativeEgressReady：出口信息不会被记录")
	}
}

// readEngineFile 读 engine 包内的源码文件（用于结构性合同用例）。
func readEngineFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(".", name))
	if err != nil {
		t.Fatalf("读 %s 失败：%v", name, err)
	}
	return string(b)
}

// TestCandidateGapLetsFailureMemoryRotate 守 0.2.212 的「候选轮换」。
//
// 真机 0.2.211（2026-12-16 19:4x，整份 vpn.log）三次点击全灭、共 189.8s：
//
//	本次第 1/3 个 … US家宽01（76.121.66.199:1212）   出口组 = 76.121.66.199 / 169-1194 / 174-1194
//	本次第 2/3 个 … US机房04（89.187.173.169:1194）  出口组 = 同一批（只换了「首选」标签）
//	本次第 3/3 个 … US机房05（89.187.173.174:1194）  出口组 = 同一批
//
// 三个中继都在 10 分钟失败记忆里 → 每轮 11s 短窗 ×3 + 17s mixed-port 复核，必然全灭；
// 而同一批 6 个同国备选里，20 分钟前刚跑通过的 64.201.104.213-1448 一次都没再被试过。
//
// 根因是**候选数 = 出口组名额**：App 只交 3 个，引擎一轮也只渲染 3 个，
// freshOpenVPNIDs 的「失败过的垫到最后」于是永远排不动（3 = 3，排了等于没排）。
//
// 这一版把 App 的候选提到 OPENVPN_GROUP_CAP=8（并跳过本次已试过的），
// 这条用例同时守两侧：App 侧常量必须大于名额数，引擎侧必须在同一份候选上
// 逐轮换出新中继。
func TestCandidateGapLetsFailureMemoryRotate(t *testing.T) {
	slots := 1 + nativeEgressAltCount // 一轮真正渲染/尝试的出口组名额

	// ① App 侧：候选数必须大于名额数，否则失败记忆重排没有余地（3=3 就是本 bug）。
	//    读的是 Kotlin 源码 —— 跨语言，读不到就跳过（engine 单包 checkout 的场合）。
	if kt, err := os.ReadFile(filepath.Join("..", "app", "src", "main", "java",
		"com", "xiaohe", "vpn", "WarpVpnService.kt")); err == nil {
		src := string(kt)
		m := regexp.MustCompile(`OPENVPN_GROUP_CAP\s*=\s*(\d+)`).FindStringSubmatch(src)
		if m == nil {
			t.Fatalf("WarpVpnService.kt 里找不到 OPENVPN_GROUP_CAP，" +
				"候选又会退回「3 个名额配 3 个候选」")
		}
		capN, _ := strconv.Atoi(m[1])
		if capN <= slots {
			t.Fatalf("App 交给引擎的候选数 %d 必须大于出口组名额 %d，"+
				"否则 freshOpenVPNIDs 的垫后逻辑永远排不动（0.2.211 真机 189.8s 全灭的根因）",
				capN, slots)
		}
		if !strings.Contains(src, "if (n.id in tried) continue") {
			t.Error("组候选时没跳过本次已试过的节点：第 2、3 次点击只会重放同一批")
		}
	}

	// ② 引擎侧：同一份 7 个同国候选，逐轮把「这一轮渲染进去的」记成失败，
	//    第 2 轮必须换出全新的一批（真机那批的 ID 原样照抄）。
	b := &warpBackend{}
	b.mu.Lock()
	b.ovpnFailed = map[string]time.Time{}
	b.mu.Unlock()
	ids := []string{
		"us-76.121.66.199-1212",
		"us-89.187.173.169-1194",
		"us-89.187.173.174-1194",
		"us-64.201.104.213-1448",
		"us-89.187.173.169-80",
		"us-89.187.173.174-80",
		"us-104.28.230.248-1838",
	}
	// 0.2.216 把并行宽度从 3 提到 5（nativeEgressAltCount=4），所以这里要凑够
	// 「2 轮 × 宽度」个候选，否则第 2 轮必然要复用第 1 轮试过的 —— 那是池子太小，
	// 不是轮换失效。真实池子里同国有 6–24 个，多补几个即可。
	for len(ids) < 2*slots {
		ids = append(ids, fmt.Sprintf("us-test-%d", len(ids)))
	}
	seen := map[string]bool{}
	for round := 0; round < 2; round++ {
		got := b.freshOpenVPNIDs(ids, func(string) {})
		if len(got) < slots {
			t.Fatalf("候选不该被删：回 %d 个，少于名额 %d", len(got), slots)
		}
		for _, id := range got[:slots] {
			if b.openVPNRecentlyFailed(id) {
				t.Fatalf("第 %d 轮又渲染到了失败记忆里的 %s：整组 %v", round+1, id, got)
			}
			if seen[id] {
				t.Fatalf("第 %d 轮和上一轮重复了 %s：整组 %v", round+1, id, got)
			}
			seen[id] = true
		}
		b.mu.Lock()
		for _, id := range got[:slots] {
			b.ovpnFailed[id] = time.Now()
		}
		b.mu.Unlock()
	}
	if len(seen) != 2*slots {
		t.Fatalf("两次点击应覆盖 %d 个不同中继，实际 %d：%v", 2*slots, len(seen), seen)
	}
}

// TestLaggyFrontUndoesWarmupMarks 守 0.2.213：**说了「不是节点的结论」，记账就得一起收回**。
//
// 真机 0.2.212（2026-12-16 22:5x）US 轮，同一轮里两句话自相矛盾：
//
//	中继 us-73.16.124.95-1960 未能起来（出口在 20s 内没能开始转发: Timeout）
//	中继 us-69.203.217.107-1489 未能起来（出口在 20s 内没能开始转发: Timeout）
//	中继全灭但前置一直在抖（最大心跳 850 ms ≥ 500 ms）：这轮不是节点的结论，换端点重来
//	…换端点重来…
//	中继 us-73.16.124.95-1960 未能起来（出口在 **11s** 内没能开始转发: Timeout）  ← 只剩短窗
//
// 判定说「不算节点的账」，可两个中继已经被写进失败记忆，换端点后的第二轮只拿到
// 11s 短窗，两秒之内又全灭，整轮 87.8s 收场 —— 用户买的是双倍等待。
func TestLaggyFrontUndoesWarmupMarks(t *testing.T) {
	ids := []string{"us-73.16.124.95-1960", "us-69.203.217.107-1489"}
	b := &warpBackend{}
	b.beginWarmupRound()
	for _, id := range ids {
		b.markOpenVPNFailed(id)
		b.noteWarmupMarked(id)
	}

	// 抖动判定之前：它们确实在记忆里（这就是矛盾的现场）。
	for _, id := range ids {
		if !b.openVPNRecentlyFailed(id) {
			t.Fatalf("%s 应该已在失败记忆里（否则这条用例没测到矛盾）", id)
		}
	}

	undone := b.undoWarmupRoundMarks()
	if len(undone) != len(ids) {
		t.Fatalf("撤销数应为 %d，实际 %v", len(ids), undone)
	}
	for _, id := range ids {
		if b.openVPNRecentlyFailed(id) {
			t.Fatalf("%s 撤销后仍在失败记忆里：下一轮还是只会拿到短窗", id)
		}
	}
	// 顺序也必须复原：垫后是按记忆算的，记忆撤了就不该再垫。
	got := b.freshOpenVPNIDs([]string{ids[0], "us-fresh"}, func(string) {})
	if got[0] != ids[0] {
		t.Fatalf("撤销后不该再垫后，实际 %v", got)
	}
	// 再撤一次必须无事可做（不许把别人的账也带下去）。
	if again := b.undoWarmupRoundMarks(); len(again) != 0 {
		t.Fatalf("重复撤销应为空，实际 %v", again)
	}
}

// TestUndoWarmupMarksOnlyTouchesThisRound 守「撤账只撤本轮的」。
//
// 上一轮（前置健康时）满窗失败是**有效证据**，抖动轮不许连它一起抹掉 ——
// 否则「换端点重来」会变成「把真正死掉的节点也洗白」。
func TestUndoWarmupMarksOnlyTouchesThisRound(t *testing.T) {
	b := &warpBackend{}
	b.markOpenVPNFailed("us-old-dead") // 上一轮满窗失败，前置当时是健康的

	b.beginWarmupRound() // 新一轮预热开始
	b.markOpenVPNFailed("us-new-failed")
	b.noteWarmupMarked("us-new-failed")

	undone := b.undoWarmupRoundMarks()
	if len(undone) != 1 || undone[0] != "us-new-failed" {
		t.Fatalf("只该撤本轮那一个，实际 %v", undone)
	}
	if !b.openVPNRecentlyFailed("us-old-dead") {
		t.Fatal("上一轮的账被一起抹掉了：有效证据不许撤")
	}
}

// TestLaggyBranchUndoesMarksIsWired 是这条修复的**结构性合同**。
//
// 上面两条用例守的是「撤销函数本身对不对」，但把 `undoWarmupRoundMarks()` 从
// 抖动那一支删掉，它们不会变红 —— 而真机的矛盾会原样回来（0.2.212 就是这样
// 一路活到 87.8s 的）。所以这里钉住接线本身。
func TestLaggyBranchUndoesMarksIsWired(t *testing.T) {
	src := readEngineFile(t, "egress_native_warp_openvpn.go")
	i := strings.Index(src, "中继全灭但前置不可信")
	if i < 0 {
		t.Fatal("找不到抖动判定的日志行：判据被改名或删掉了")
	}
	tail := src[i : i+min(len(src)-i, 2000)]
	if !strings.Contains(tail, "undoWarmupRoundMarks") {
		t.Error("抖动那一支没有撤销本轮失败记忆：判定说「不是节点的结论」，记账却留着，" +
			"换端点重来只会拿到 11s 短窗（真机 0.2.212 US 轮 87.8s 的成因）")
	}
}

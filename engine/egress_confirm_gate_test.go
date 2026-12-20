package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestEgressMixedPortConfirmGate 钉住「全灭之后要不要再烧一个窗口做复核」（0.2.181）。
//
// 依据（0.2.180 真机两轮，各 51s）：
//
//	[tunnel] OpenVPN 出口：中继 jp-126.47.113.94-1982 未能起来（出口在 20s 内没能开始转发: Timeout）
//	[tunnel] OpenVPN 出口：中继 jp-175.177.44.198-1836 未能起来（…）
//	[tunnel] OpenVPN 出口：中继 jp-131.147.41.6-1195 未能起来（…）
//	[tunnel] 并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
//	[tunnel] OpenVPN 出口握手中…（17s，第 3 次）
//	[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发 … 耗时=51.5s
//
// 那一整轮里**一条 `handshake complete` 都没有** —— 复核只能得出同一个结论。
func TestEgressMixedPortConfirmGate(t *testing.T) {
	cases := []struct {
		name            string
		knowsEvidence   bool
		sawHandshake    bool
		delayBroken     bool
		repeatHandshake bool
		want            bool
	}{
		// 没有观察口（订阅模式）：保持 0.2.174 旧行为，照做复核。
		{"没有观察口", false, false, false, false, true},
		{"没有观察口但已握手", false, true, false, false, true},
		// 有观察口、见过握手/保活：这正是 0.2.174 要救的形状（delay 测不出）。
		{"见过握手", true, true, false, false, true},
		// 有观察口、一条都没握上：复核没有依据，白烧一个窗口。
		{"一条都没握上", true, false, false, false, false},
		// 0.2.186：delay 检测自己报错 = 探测废了，不是链路死，仍值得复核。
		{"delay 检测报错", true, false, true, false, true},
		{"delay 报错且已握手", true, true, true, false, true},
		// 0.2.214：同一出口一个窗口里握了又掉、掉了再握（peer-id 一直换）——
		// 那是中继自己挂不住，不是 delay 测不出，复核只会再烧一个窗口。
		{"反复重握手", true, true, false, true, false},
		// delay 报错是独立证据：接口废了，与出口抖不抖无关，仍复核。
		{"反复重握手但 delay 报错", true, true, true, true, true},
		// 反复重握手在「没握过手」的轮次里不改变结论（本来就不复核）。
		{"反复重握手且无握手证据", true, false, false, true, false},
	}
	for _, c := range cases {
		if got := egressMixedPortConfirmAllowed(c.knowsEvidence, c.sawHandshake, c.delayBroken, c.repeatHandshake); got != c.want {
			t.Errorf("%s：应为 %v，实际 %v", c.name, c.want, got)
		}
	}
}

// TestOpenVPNWatchHandshakeEvidence 钉住「哪几句算出口握手过」。
func TestOpenVPNWatchHandshakeEvidence(t *testing.T) {
	yes := []string{
		"[mihomo] [OpenVPN](openvpn-exit~2) handshake complete: prefixes=[10.211.1.45/32] routes=[] peer-id=16777215 dns=[10.211.254.254 8.8.8.8] redirect=true block-ipv6=false",
		"[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle",
		"[mihomo] [OpenVPN](openvpn-exit) sent ping packet after 10s idle",
	}
	for _, line := range yes {
		if !openvpnHandshakeLine(line) {
			t.Errorf("这句是「出口还活着」的证据，必须认出来：%q", line)
		}
	}
	no := []string{
		"[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m45s",
		"[mihomo] Closing outdated proxy [openvpn-exit~1]",
		"[mihomo] [WG](warp-base) peer(x) - Received handshake response",
		"[tunnel] OpenVPN 出口：中继 jp-1.2.3.4-1195 未能起来（出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）",
		"",
	}
	for _, line := range no {
		if openvpnHandshakeLine(line) {
			t.Errorf("这句不是握手证据：%q", line)
		}
	}

	// 观察器状态：没看过日志时为 false；看过一行保活后为 true；nil 安全。
	var nilWatch *openvpnWatch
	if nilWatch.everHandshook() {
		t.Fatal("nil watch 的 everHandshook 必须是 false（=没有证据）")
	}
	w := newOpenVPNWatch(func(string) {}, func(string) {})
	if w.everHandshook() {
		t.Fatal("新建的 watch 还没见过握手，应为 false")
	}
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle")
	if !w.everHandshook() {
		t.Fatal("见过保活之后必须为 true")
	}
	// 死亡行不许把证据清掉：它证明的是「这条出口现在死了」，不是「从没握过手」。
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m45s")
	if !w.everHandshook() {
		t.Fatal("死亡行不该抹掉「曾经握过手」这个事实")
	}
}

// TestOpenVPNDelayBrokenDetector 钉住「哪段错误是 delay 检测自己废了」（0.2.186）。
//
// 真机 0.2.185 第 3 个节点原文：
//
//	[tunnel] OpenVPN 出口：中继 jp-133.32.180.119-5642 未能起来
//	         （出口在 8s 内没能开始转发: An error occurred in the delay test → https://1.1.1.1/cdn-cgi/trace）
func TestOpenVPNDelayBrokenDetector(t *testing.T) {
	if !openvpnDelayBroken("出口在 8s 内没能开始转发: An error occurred in the delay test → https://1.1.1.1/cdn-cgi/trace") {
		t.Fatal("delay 检测报错必须认出来：它说明探测废了，不是链路死")
	}
	for _, msg := range []string{
		"出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/",
		"出口在 20s 内没能开始转发: https://8.8.8.8/ → Timeout",
		"出口拒绝登录: openvpn authentication failed: AUTH_FAILED",
		"",
	} {
		if openvpnDelayBroken(msg) {
			t.Errorf("这不是 delay 检测报错，不该拿它当复核依据：%q", msg)
		}
	}
}

// TestOpenVPNAuthFailedIsDiagnosticOnly 钉住「凭据被拒只计数、不记失败记忆」（0.2.188）。
//
// 真机原文（没有出口名，分不清是哪条）：
//
//	[mihomo] [TCP] dial 订阅出口 (match Match/) 198.18.0.1:58… --> www.google.com:443
//	         error: make OpenVPN handshake: openvpn authentication failed: AUTH_FAILED
//
// 所以它不能写进 openvpnWatch.dead（那会把「对不上节点」的行也变成失败记忆），
// 但次数要留出来：它是「同源并发登录」的唯一线索。
func TestOpenVPNAuthFailedIsDiagnosticOnly(t *testing.T) {
	var lines []string
	marked := 0
	w := newOpenVPNWatch(func(s string) { lines = append(lines, s) }, func(string) { marked++ })

	for i := 0; i < 5; i++ {
		w.observe("[mihomo] [TCP] dial 订阅出口 (match Match/) 198.18.0.1:5000" +
			" --> www.google.com:443 error: make OpenVPN handshake: openvpn authentication failed: AUTH_FAILED")
	}
	if got := w.authFailSummary(); got == "" || !strings.Contains(got, "5 次凭据被拒") {
		t.Fatalf("小结应写 5 次凭据被拒，实际 %q", got)
	}
	if marked != 0 {
		t.Fatalf("AUTH_FAILED 不许写失败记忆（分不清是哪条出口），实际记了 %d 次", marked)
	}
	if n := len(lines); n != 3 {
		t.Fatalf("只报前三次（避免刷屏），实际 %d 行：%v", n, lines)
	}
	// 没有 AUTH_FAILED 的会话不该有这一行。
	clean := newOpenVPNWatch(func(string) {}, func(string) {})
	if got := clean.authFailSummary(); got != "" {
		t.Fatalf("一次都没有时不该打小结，实际 %q", got)
	}
}

// TestRepeatedHandshakeCounting 守 0.2.214 的计数口径。
//
// 门的判据是「同一条出口**反复**重握手」，所以计数的两条边界必须钉住：
//   - 一次握手 + 任意多条 `sent ping packet`（保活）**不算**反复 —— 那是隧道很稳；
//   - 同一条出口 ≥2 次 `handshake complete` 才算 —— 真机 2026-12-17 07:0x 那轮
//     出现 4 次、peer-id 依次 163/133/165/24，正是「握上又掉、掉完再握」。
func TestRepeatedHandshakeCounting(t *testing.T) {
	w := newOpenVPNWatch(func(string) {}, func(string) {})
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) handshake complete: " +
		"prefixes=[fd15:53b6:dead::2/64 10.42.0.146/21] routes=[] peer-id=133 dns=[10.42.0.1]")
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle")
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 10s idle")
	if w.repeatHandshake() {
		t.Fatal("一次握手 + 保活不算反复：判定会把「这条隧道很稳」也判成抖")
	}
	if !w.everHandshook() {
		t.Fatal("握手证据没记上（0.2.181 的门就靠它）")
	}
	for i := 0; i < 3; i++ {
		w.observe(fmt.Sprintf("[mihomo] [OpenVPN](openvpn-exit~2) handshake complete: "+
			"prefixes=[10.42.0.158/21] routes=[] peer-id=%d", 160+i))
	}
	if !w.repeatHandshake() {
		t.Fatal("同一条出口 4 次 handshake complete 必须判成反复重握手")
	}
	if got := w.repeatHandshakeExits(); len(got) != 1 || got[0] != "openvpn-exit~2" {
		t.Fatalf("只有 exit~2 反复，实际 %v", got)
	}
	if !strings.Contains(strings.Join(w.repeatHandshakeExits(), ","), "openvpn-exit~2") {
		t.Fatal("日志里要点名是哪条出口在抖")
	}
}

// TestRepeatHandshakeScopedToEvidencedExit 守 0.2.214 判据收窄：
// 只有「本轮要复核的那条出口」（有活着证据的，没有则当前在用）反复重握手才跳过复核；
// 备选出口在后台反复重握手不能误杀那次复核。
func TestRepeatHandshakeScopedToEvidencedExit(t *testing.T) {
	w := newOpenVPNWatch(func(string) {}, func(string) {})
	w.bind(&nativeEgressCandidates{NodeIDs: []string{"jp-1.2.3.4-1195", "jp-5.6.7.8-1195"}})
	// 备选 exit~1 反复重握手；当前在用/有证据的是 exit（首选）。
	for i := 0; i < 2; i++ {
		w.observe(fmt.Sprintf("[mihomo] [OpenVPN](openvpn-exit~1) handshake complete: peer-id=%d", i))
	}
	w.observe("[mihomo] [OpenVPN](openvpn-exit) sent ping packet after 20s idle")
	if w.repeatHandshake() {
		t.Fatal("只有备选反复重握手时不该跳过 mixed-port 复核")
	}
	if !egressMixedPortConfirmAllowed(true, true, false, w.repeatHandshake()) {
		t.Fatal("备选抖、当前出口有过证据时应允许复核")
	}

	// 现在有证据的那条自己反复重握手 → 仍要跳过。
	for i := 0; i < 2; i++ {
		w.observe(fmt.Sprintf("[mihomo] [OpenVPN](openvpn-exit) handshake complete: peer-id=%d", 10+i))
	}
	if !w.repeatHandshake() {
		t.Fatal("有证据的出口反复重握手必须判成反复")
	}
	if egressMixedPortConfirmAllowed(true, true, false, w.repeatHandshake()) {
		t.Fatal("有证据的出口反复重握手时应跳过复核")
	}
	if !egressMixedPortConfirmAllowed(true, true, true, w.repeatHandshake()) {
		t.Fatal("delay 报错优先于反复重握手，仍应允许复核")
	}
	// 没有证据也没有 active 时退回「不判反复」（不误杀）。
	empty := newOpenVPNWatch(func(string) {}, func(string) {})
	if empty.repeatHandshake() {
		t.Fatal("没有任何出口证据时不应判反复重握手")
	}
	// nil 观察口：不能 panic（订阅模式没有观察口，走 0.2.174 旧行为）。
	var nilWatch *openvpnWatch
	if nilWatch.repeatHandshake() {
		t.Fatal("nil watch 的 repeatHandshake 必须是 false")
	}
	if got := nilWatch.repeatHandshakeExits(); got != nil {
		t.Fatalf("nil watch 的 repeatHandshakeExits 应为 nil，实际 %v", got)
	}
}

// TestFrontSessionDeadSkipsWarmup 守 0.2.215：前置会话断了就别再预热中继。
//
// 真机 0.2.214（2026-12-17 08:0x）55.2s 那轮：内核自报前置重握手 1/2/3 次，每次都是
// `Handshake did not complete after 5 seconds`，中间还插了一句
// `前置 10s 内没能确认可过数据，仍然尝试拉起 OpenVPN 出口（可能超时）` ——
// 中继是跑在前置**里面**的，前置的 wireguard 会话都没建起来，中继再健康也不可能转发。
// 那一轮等于拿 20s×3 个候选去重复确认一件已知的事。
func TestFrontSessionDeadSkipsWarmup(t *testing.T) {
	for _, c := range []struct {
		flaps int
		want  bool
	}{
		{0, false}, // 健康轮：flaps 是 0–1
		{1, false},
		{2, false}, // 探测那边的早判线，不是这里的
		{3, true},  // 日志里数到 3 就是会话已断
		{5, true},
	} {
		if got := frontSessionDead(c.flaps); got != c.want {
			t.Errorf("flaps=%d 应为 %v，实际 %v", c.flaps, c.want, got)
		}
	}
	// 阈值必须与日志口径一致：<3 不许早退，否则会砍掉「前置抖一下但中继能起来」的轮次。
	if frontFlapsDead < 3 {
		t.Fatalf("frontFlapsDead=%d 太激进：0.2.185 的探测早判线就是 2 次，", frontFlapsDead)
	}
}

// TestFrontSessionDeadGateIsWired 是这条早退的**接线合同**。
//
// 断言它必须出现在「给候选起预热 goroutine」之前，并且真的返回
// errWarpBaseNoDataPlane（否则上层不会走「换端点重来」那一支，只会整轮失败）。
func TestFrontSessionDeadGateIsWired(t *testing.T) {
	src := readEngineFile(t, "egress_native_openvpn_connect.go")
	gate := strings.Index(src, "frontSessionDead(n)")
	if gate < 0 {
		t.Fatal("找不到前置会话早退判据：要么被删了，要么改名了")
	}
	spawn := strings.Index(src, "for i, nodeID := range cands.NodeIDs")
	if spawn < 0 {
		t.Fatal("找不到候选预热循环")
	}
	if gate > spawn {
		t.Error("早退判据在预热循环之后：那时 20s×候选 已经烧掉了")
	}
	tail := src[gate:spawn]
	if !strings.Contains(tail, "errWarpBaseNoDataPlane") {
		t.Error("早退必须返回 errWarpBaseNoDataPlane：那是「换端点重来」的唯一暗号")
	}
	if !strings.Contains(tail, "return") {
		t.Error("早退必须 return，不许继续往下走")
	}
}

// TestParallelWarmupWidth 守 0.2.216：一次点击要覆盖多于 3 条中继。
//
// 真机两份日志（0.2.214 / 0.2.215，2026-12-17 08:0x 与 11:1x）里，
// `出口在 20s 内没能开始转发` 共出现 5 次 + 12 次，每一次都是**同一批 3 条**在
// 一个窗口里团灭 —— 而 App 明明交了 8 个同国候选进来（0.2.212），剩下 5 个
// 一次都没被试过，只能等用户再点一次。
//
// 预热是并行的，所以加宽不增加失败轮时长；这条用例守住「别再退回 3 条」。
func TestParallelWarmupWidth(t *testing.T) {
	width := 1 + nativeEgressAltCount
	if width < 5 {
		t.Fatalf("并行预热宽度降到 %d：死批团灭时一次点击只覆盖 %d 条中继，"+
			"而同国候选经常有 6–24 个（0.2.212 起 App 交 8 个）", width, width)
	}
	// 排名必须是**比宽度更严的**上限：条数一多就逐条量 4s，成功路径会被拖慢。
	if nativeRelayRankMax > width {
		t.Fatalf("排名上限 %d 超过渲染宽度 %d：会出现「渲染了却不让它参与排名」", nativeRelayRankMax, width)
	}
	// App 侧必须交得够：组里的候选数少于渲染宽度时，多出来的槽位等于浪费。
	if kt, err := readAppFile("WarpVpnService.kt"); err == nil {
		m := regexp.MustCompile(`OPENVPN_GROUP_CAP\s*=\s*(\d+)`).FindStringSubmatch(kt)
		if m == nil {
			t.Fatal("读不到 App 的 OPENVPN_GROUP_CAP")
		}
		if n, _ := strconv.Atoi(m[1]); n < width {
			t.Fatalf("App 只交 %d 个候选，引擎却要渲染 %d 条：多出来的槽位没有候选可填", n, width)
		}
	}
}

// readAppFile 读 App 侧的 Kotlin 源码（跨语言合同用例用；读不到就跳过）。
func readAppFile(name string) (string, error) {
	p := filepath.Join("..", "app", "src", "main", "java", "com", "xiaohe", "vpn", name)
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// TestPickConfirmExit 守 0.2.218：全灭之后的复核要打**给出证据的那条**出口。
//
// 真机 2026-12-17 19:0x 的 81.1s 轮：证据来自备选（`[OpenVPN](openvpn-exit~1) sent
// ping packet after 15s idle`），五条候选全超时，复核却固定打首选 —— 17 秒白烧。
func TestPickConfirmExit(t *testing.T) {
	cands := &nativeEgressCandidates{NodeIDs: []string{"ru-a", "ru-b", "ru-c"}}
	alt1, ok := cands.AltName(1)
	if !ok {
		t.Fatal("候选 1 应有出口名")
	}
	// ① 有证据的是备选 → 复核打它。
	name, node := pickConfirmExit(cands, alt1, "ru-b")
	if name != alt1 || node != "ru-b" {
		t.Fatalf("有证据的备选应被选中，实际 %q/%q", name, node)
	}
	// ② 证据不属于本次候选集（比如上一轮的内核）→ 退回首选。
	name, node = pickConfirmExit(cands, "openvpn-exit~9", "ru-old")
	if first, _ := cands.AltName(0); name != first || node != "ru-a" {
		t.Fatalf("拿不到有效证据时应退回首选，实际 %q/%q", name, node)
	}
	// ③ 完全没有证据 → 首选（0.2.174 的旧行为）。
	if name, node = pickConfirmExit(cands, "", ""); node != "ru-a" {
		t.Fatalf("没证据时用首选，实际 %q/%q", name, node)
	}
	// ④ nil 安全。
	if name, node = pickConfirmExit(nil, "openvpn-exit~1", "ru-b"); name != "" || node != "" {
		t.Fatalf("没有候选时应返回空，实际 %q/%q", name, node)
	}
}

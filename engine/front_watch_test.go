package engine

import (
	"errors"
	"strings"
	"testing"
)

// TestFrontFlapDetector 钉住「哪几句内核日志才算前置断了」（0.2.159）。
//
// 这两句话是逐字从真机日志抄的，所以用例里也用逐字原文：一旦 mihomo 改了措辞，
// 这里会先失败，而不是等下一轮真机日志里「心跳全是通的、重握手 0 次」再回头查。
func TestFrontFlapDetector(t *testing.T) {
	flaps := []string{
		"[WG](warp-base) peer(abc) - Handshake did not complete after 5 seconds, retrying (try 2)",
		// mihomo 把 (try N) 的 N 越加越大时会换行写，前缀一样就算。
		"Handshake did not complete after 5 seconds, retrying (try 18)",
	}
	for _, line := range flaps {
		if !frontFlapLine(line) {
			t.Errorf("这句是前置断了，必须认出来：%q", line)
		}
	}
	healthy := []string{
		// 0.2.179：这句是**正常空闲维护**（§6 第 1 条已证伪它当故障用）。
		// 真机上它一边刷、链路一边在 336KB/s 传字节，数进来就会摘掉健康端点。
		"[mihomo] [WG](warp-base) peer(...) - Retrying handshake because we stopped hearing back after 15 seconds",
		"[WG](warp-base) peer(...) - Sending keepalive packet",
		"[WG](warp-base) peer(...) - Received handshake response",
		"[WG](warp-base) peer(...) - Sending handshake initiation",
		"[内核] 配置与当前生效的一致，跳过整份替换（不重建出站）",
		"[mihomo] [OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m47s",
		"",
	}
	for _, line := range healthy {
		if frontFlapLine(line) {
			t.Errorf("这句是正常链路维护，不能算断：%q", line)
		}
	}
}

// TestFrontWatchSummary 钉住小结的口径：没有心跳也没有重握手时**不打**（免得每轮
// 连接都多一行噪音），有任一数据时把「通/总、最长连续失败、重握手次数」都写出来。
func TestFrontWatchSummary(t *testing.T) {
	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })

	if got := w.summary(); got != "" {
		t.Fatalf("一条数据都没有时不该打小结，实际 %q", got)
	}
	w.logSummary()
	if len(lines) != 0 {
		t.Fatalf("空小结不该落日志，实际 %v", lines)
	}

	// 心跳：通、通、连续两次失败。
	w.note(120, "", nil)
	w.note(180, "", nil)
	w.note(0, "Timeout", nil)
	w.note(0, "", errors.New("控制器未就绪"))
	// 内核自报一次重握手（同时要落一行带原文的日志）。
	w.observe("[WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying (try 3)")

	s := w.summary()
	for _, want := range []string{"心跳 2/4 通", "最长连续失败 2 次", "重握手 1 次", "会话累计 1 次"} {
		if !strings.Contains(s, want) {
			t.Errorf("小结里应含 %q，实际 %q", want, s)
		}
	}
	// 心跳失败要带上失败原因（err 为空时用 msg），否则现场无法判断是哪一类。
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "Timeout") || !strings.Contains(joined, "控制器未就绪") {
		t.Errorf("心跳失败必须写清原因，实际：\n%s", joined)
	}
	if !strings.Contains(joined, "Handshake did not complete") {
		t.Errorf("重握手那一行必须带内核原文，实际：\n%s", joined)
	}
	// 只有 observe 命中的行才计数：健康行不能把 flaps 顶上去。
	w.observe("[WG](warp-base) peer(x) - Sending keepalive packet")
	if got := w.summary(); !strings.Contains(got, "重握手 1 次") {
		t.Errorf("健康日志不该被算成重握手，实际 %q", got)
	}
}

// ── 0.2.180：重握手要「有应答来销账」才算真断 ──────────────────────────────

// TestFrontHealLineDetector 钉住「哪几句算又握上了」。
//
// 两句都是 0.2.179 真机日志里逐字抄的，而且都是**紧跟在**那句
// `Handshake did not complete after 5 seconds` 之后出现的：
//
//	[mihomo] [WG](warp-base) peer(…) - Received handshake response
//	[mihomo] [WG](warp-base) awg: transport packet lined up with another msg type
func TestFrontHealLineDetector(t *testing.T) {
	heal := []string{
		"[mihomo] [WG](warp-base) peer(bmXO…fgyo) - Received handshake response",
		"[mihomo] [WG](warp-base) awg: transport packet lined up with another msg type",
	}
	for _, line := range heal {
		if !frontHealLine(line) {
			t.Errorf("这句说明链路又通了，必须认出来：%q", line)
		}
		// 它不能同时被当成断线判据或空闲判据，否则退回逻辑会被提前吃掉。
		if frontFlapLine(line) || frontIdleLine(line) {
			t.Errorf("自愈句不许落进断线/空闲判据：%q", line)
		}
	}
	notHeal := []string{
		"[WG](warp-base) peer(…) - Sending handshake initiation",
		"[WG](warp-base) peer(…) - Special junks sent",
		"[WG](warp-base) peer(…) - Sending keepalive packet",
		"[OpenVPN](openvpn-exit) sent ping packet after 20s idle",
		"",
	}
	for _, line := range notHeal {
		if frontHealLine(line) {
			t.Errorf("这句不是应答，不能拿来销账：%q", line)
		}
	}
}

// TestFrontFlapSelfHeals 是 0.2.180 的行为合同。
//
// 真机 0.2.179 的形状（数据面已通、egress=775KB/s 的那一轮）：
//
//	[front] 内核自报前置重握手（第 1 次）：… Handshake did not complete after 5 seconds, retrying (try 2)
//	[mihomo] … Received handshake response          ← 同一秒就握上了
//	[front] 内核自报前置重握手（第 2 次）：… retrying (try 3)
//
// 旧口径下这是 2 次「会话断了」，六次就摘端点；新口径下每次都被销账，
// 计数回到 0 —— 一条正在 800KB/s 传字节的链路不该被扔进垃圾桶。
func TestFrontFlapSelfHeals(t *testing.T) {
	var lines []string
	var fires int
	w := newFrontWatch(func(s string) { lines = append(lines, s) })
	w.setFloodHook(func(int) { fires++ })

	flap := "[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying (try 2)"
	heal := "[mihomo] [WG](warp-base) peer(x) - Received handshake response"
	for i := 0; i < 10; i++ { // 真机一轮里能出现 5 次以上
		w.observe(flap)
		w.observe(heal)
	}

	if got := w.flapsNow(); got != 0 {
		t.Fatalf("每次重握手都有应答销账，flaps 应为 0，实际 %d —— 会把健康端点摘掉", got)
	}
	// 0.2.224：已销账口径给探测/诊断看；flood 阈值看 rawFlaps，自愈不回减。
	if got := w.rawFlapsNow(); got != 10 {
		t.Fatalf("rawFlaps 应累计到 10（自愈不回减），实际 %d", got)
	}
	if fires != 1 {
		t.Fatalf("rawFlaps 越过阈值应触发一次摘端点，实际 %d 次", fires)
	}
	s := w.summary()
	if !strings.Contains(s, "会话累计 10 次") {
		t.Errorf("小结必须写出会话累计重握手次数（rawFlaps），实际 %q", s)
	}
	if !strings.Contains(s, "另有 10 次重握手后自愈") {
		t.Errorf("小结必须写出销账次数（否则 0 次会被读成内核没重握手），实际 %q", s)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "自愈") {
		t.Errorf("每次销账要落一行，实际：\n%s", joined)
	}
}

// TestFrontFlapStillFloodsWithoutHeal 守「真断照旧摘端点」。
//
// 0.2.166 的形状：连续 `try 2…19`，中间**没有任何**应答。没人销账，
// 计数必须一路涨到阈值并把端点摘掉 —— 这是 0.2.180 不许弄丢的能力。
func TestFrontFlapStillFloodsWithoutHeal(t *testing.T) {
	var fire int
	w := newFrontWatch(func(string) {})
	w.setFloodHook(func(rawFlaps int) { fire = rawFlaps })

	flap := "[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying (try 2)"
	for i := 0; i < frontFlapFlood+3; i++ {
		w.observe(flap)
	}
	if got := w.flapsNow(); got != frontFlapFlood+3 {
		t.Fatalf("没有应答销账时计数必须照涨，实际 %d", got)
	}
	if fire != frontFlapFlood {
		t.Fatalf("阈值 %d 处应触发一次摘端点，实际 %d", frontFlapFlood, fire)
	}
	if s := w.summary(); strings.Contains(s, "自愈") {
		t.Errorf("一次销账都没有时不许写「自愈」：%q", s)
	}
}

// TestFrontFlapNeedsOwnHeal 守「一条应答只能销一次账」。
//
// 真机里 `Received handshake response` 在健康会话里会成片出现（每次 rekey 都有），
// 如果一句应答就能把整轮计数清零，那真断的会话也会被抹平。
func TestFrontFlapNeedsOwnHeal(t *testing.T) {
	w := newFrontWatch(func(string) {})
	heal := "[mihomo] [WG](warp-base) peer(x) - Received handshake response"
	flap := "[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying (try 2)"

	// 没有任何未销账的计数时，应答不产生副作用（也不刷日志）。
	w.observe(heal)
	if got := w.flapsNow(); got != 0 {
		t.Fatalf("没有待销账的计数时应答不该改数，实际 %d", got)
	}

	// 两次重握手只来一条应答：只退一次。
	w.observe(flap)
	w.observe(flap)
	w.observe(heal)
	if got := w.flapsNow(); got != 1 {
		t.Fatalf("一条应答只销一次账，flaps 应为 1，实际 %d", got)
	}
	if got := w.flapsNow(); got >= 2 {
		t.Fatalf("自愈应回退已销账 flaps，当前 %d", got)
	}
	if got := w.summary(); !strings.Contains(got, "重握手 1 次") {
		t.Errorf("小结应写重握手 1 次，实际 %q", got)
	}
}

// TestFrontSessionDeadUsesRawFlapsAfterSelfHeal 守住 frontSessionDead 必须吃 rawFlapsNow：
// 每次重握手都自愈时 flapsNow 归零，但会话累计仍达到 3 次，必须判为已断。
func TestFrontSessionDeadUsesRawFlapsAfterSelfHeal(t *testing.T) {
	fw := newFrontWatch(nil)
	for i := 0; i < 3; i++ {
		fw.observe("[WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying")
		fw.observe("[WG](warp-base) peer(x) - Received handshake response")
	}
	if got := fw.flapsNow(); got != 0 {
		t.Fatalf("自愈后 flapsNow 期望 0，实际 %d", got)
	}
	if got := fw.rawFlapsNow(); got != 3 {
		t.Fatalf("rawFlapsNow 期望 3，实际 %d", got)
	}
	if !frontSessionDead(fw.rawFlapsNow()) {
		t.Fatal("rawFlaps>=3 应判定前置会话已断")
	}
}

// TestFrontWatchResetsPerEndpoint 钉住「账记在端点上，不跟着人走」（0.2.180）。
//
// 真机 0.2.179 原文：新端点 8.6.112.106（刚实测 577KB/s 达标）一上来就继承了
// 上一个端点的 5 次重握手，自己第一次失败就把计数顶到 6 → 被摘掉。
func TestFrontWatchResetsPerEndpoint(t *testing.T) {
	var fire int
	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })
	w.setFloodHook(func(rawFlaps int) { fire = rawFlaps })

	flap := "[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying (try 2)"
	w.noteEndpoint("8.6.112.7:2408")
	for i := 0; i < frontFlapFlood-1; i++ { // 5 次，未到阈值
		w.observe(flap)
	}
	if got := w.flapsNow(); got != frontFlapFlood-1 {
		t.Fatalf("端点 A 应记 %d 次，实际 %d", frontFlapFlood-1, got)
	}

	// 换端点：账清零，且阈值可以再触发一次。
	w.noteEndpoint("8.6.112.106:2408")
	if got := w.flapsNow(); got != 0 {
		t.Fatalf("换端点后计数必须清零，实际 %d —— 新端点会替旧端点背锅", got)
	}
	if got := w.rawFlapsNow(); got != 0 {
		t.Fatalf("换端点后 rawFlaps 必须清零，实际 %d", got)
	}
	for i := 0; i < frontFlapFlood; i++ {
		w.observe(flap)
	}
	if fire != frontFlapFlood {
		t.Fatalf("新端点自己数到 %d 次时仍要摘端点，实际触发 %d", frontFlapFlood, fire)
	}
	if joined := strings.Join(lines, "\n"); !strings.Contains(joined, "换了前置端点") {
		t.Errorf("换端点要落一行说明，实际：\n%s", joined)
	}

	// 同一个端点再报一次：不许清零（否则计数永远涨不上去，摘端点失效）。
	w.noteEndpoint("8.6.112.106:2408")
	if got := w.flapsNow(); got != frontFlapFlood {
		t.Fatalf("端点没变时不许清零，实际 %d", got)
	}
}

// TestFrontWatchEndpointResetsSession 钉住「换端点 = 换会话」连心跳账一起清（0.2.221）。
//
// 真机 0.2.220 第 1 轮：端点 A 连续慢/失败触发「换端点重来」，端点 B 随后
// 10/10 全通（166–177ms、重握手 0 次），但 laggy() 仍拿旧会话的账判「前置
// 一直在抖」，再次撤销中继失败记忆、再换端点，整轮 123.3s 以失败结束。换端点后
// 新会话必须有自己的心跳账，不能继承旧端点的延迟、失败、连续异常或自愈计数。
func TestFrontWatchEndpointResetsSession(t *testing.T) {
	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })
	flap := "[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying (try 2)"
	heal := "[mihomo] [WG](warp-base) peer(x) - Received handshake response"

	w.noteEndpoint("8.6.112.124:2408")

	// 端点 A 的一整本账：一次 908ms 成功、一次失败、一次控制器没问到、
	// 一次重握手后自愈。
	w.note(908, "", nil)
	w.note(0, "Timeout", nil)
	w.notePortDown("connection refused", nil)
	w.observe(flap)
	w.observe(heal)

	if !w.laggy() {
		t.Fatal("端点 A 连续慢/失败（908ms 成功 + 失败），slowStreak=2，laggy() 应成立")
	}
	if got := w.slowStreakNow(); got != 2 {
		t.Fatalf("端点 A 的 slowStreak 应为 2，实际 %d", got)
	}
	if got := w.maxLatencyMs(); got != 908 {
		t.Fatalf("端点 A 的 maxLatencyMs 应为 908，实际 %d", got)
	}
	if s := w.summary(); !strings.Contains(s, "另有 1 次重握手后自愈") || !strings.Contains(s, "1 次没问到") {
		t.Fatalf("端点 A 的小结应含自愈与没问到计数，实际 %q", s)
	}

	// 换端点：整本会话账清零。
	w.noteEndpoint("8.6.112.252:2408")
	if w.laggy() {
		t.Fatal("换端点后仍拿旧端点的最大延迟判抖：新端点会被旧结论连坐")
	}
	if got := w.slowStreakNow(); got != 0 {
		t.Fatalf("换端点后 slowStreak 必须清零，实际 %d", got)
	}
	if got := w.maxLatencyMs(); got != 0 {
		t.Fatalf("换端点后 maxLatencyMs 必须清零，实际 %d", got)
	}
	if got := w.flapsNow(); got != 0 {
		t.Fatalf("换端点后 flaps 必须清零，实际 %d", got)
	}
	if got := w.summary(); got != "" {
		t.Fatalf("换端点后、新会话还没有任何心跳与重握手时，小结应为空，实际 %q", got)
	}
	if joined := strings.Join(lines, "\n"); !strings.Contains(joined, "换了前置端点") {
		t.Errorf("换端点要落一行说明，实际：\n%s", joined)
	}

	// 新会话只记自己的账：一次 170ms 心跳，不抖、不继承旧失败与自愈次数。
	w.note(170, "", nil)
	if w.laggy() {
		t.Fatal("新端点 170ms 心跳被判成抖")
	}
	if got := w.maxLatencyMs(); got != 170 {
		t.Fatalf("新端点的 maxLatencyMs 应为 170，实际 %d", got)
	}
	s := w.summary()
	if !strings.Contains(s, "心跳 1/1 通") {
		t.Fatalf("新端点的小结只该算它自己的心跳，实际 %q", s)
	}
	if strings.Contains(s, "自愈") || strings.Contains(s, "没问到") || strings.Contains(s, "最长连续失败 1 次") {
		t.Fatalf("新端点的小结继承了旧端点的账：%q", s)
	}

	// 同一个端点再报一次：不许清零（否则计数器永远涨不上去）。
	// 此时新会话只有一次 908ms 慢成功（slowStreak=1），再补一次失败才成立。
	w.note(908, "", nil)
	if w.laggy() {
		t.Fatal("单次 908ms 慢成功不应判成抖")
	}
	w.note(0, "Timeout", nil)
	w.noteEndpoint("8.6.112.252:2408")
	if got := w.maxLatencyMs(); got != 908 || !w.laggy() {
		t.Fatalf("端点没变时不许清零，maxLatencyMs=%d laggy=%v", got, w.laggy())
	}
	if got := w.slowStreakNow(); got != 2 {
		t.Fatalf("端点没变时 slowStreak 应保持 2，实际 %d", got)
	}

	// nil 不能 panic。
	var nilW *frontWatch
	nilW.noteEndpoint("8.6.112.7:2408")
}

package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/warp"
)

// TestSelfcheckVerdict 钉住 [selfcheck] 的四条结论。
//
// 这四条的边界是 docs/kb-index.md 用真机日志反推出来的，改阈值等于改判据，
// 所以让测试把它们钉死：以后谁调 selfcheckGoodBps，这里必须一起改。
func TestSelfcheckVerdict(t *testing.T) {
	const good = selfcheckGoodBps // 1 MB/s
	cases := []struct {
		name     string
		upstream int64
		tunnel   int64
		egress   int64
		verdict  string
		// wantHint / notHint 只给「文案本身是判据的一部分」的那几档用：
		// both_low 的 hint 必须把「分不清」说出来，绝不能写「出口自测够快」。
		wantHint string
		notHint  string
	}{
		// 两档都低：端点抽奖 / 运营商。0.2.110 的 5 Mbps 端点就是这一格。
		{"both slow", good / 8, good / 4, 0, "upstream_low", "", ""},
		// 上游高、隧道低：本机转发段。0.2.107 的 9615 vs 500 KB/s 就是这一格。
		{"upstream fast tunnel slow", good * 8, good / 2, 0, "forward_slow", "", ""},
		// 隧道够快：链没问题。
		{"ok", good * 4, good * 2, 0, "ok", "", ""},
		// 没有上游基线（订阅/直连节点）时不能下「换节点」的结论。
		{"no baseline", 0, good / 4, 0, "tunnel_slow_no_baseline", "", ""},
		// 测不出来 ≠ 慢。
		{"unreachable", good, 0, 0, "tunnel_unreachable", "", ""},
		// 真机原样：WARP 前置 10 MB/s，JP 出口节点自测 263 KB/s，隧道 249 KB/s。
		// 结论必须是「出口节点是瓶颈」，而不是「本机转发慢」。
		{"egress is the cap", 10361 * 1024, 249 * 1024, 263 * 1024, "egress_limited", "", ""},
		// 同上但出口自测 5 MB/s 而隧道只有 200 KB/s：这才是我们转发段的问题。
		{"egress fast tunnel slow", 10361 * 1024, 200 * 1024, 5 * 1024 * 1024, "forward_slow", "", ""},
		// 真机 0.2.221 的原文：出口 634 KB/s、隧道 172 KB/s，两个都低于地板。
		// 出口并不比隧道快 1.5 倍以上，但也够不上「出口够快」—— 这一档以前落到
		// default 被判成 forward_slow（「换节点无效」），把用户指向了错的方向。
		{
			"both low with egress", 10361 * 1024, 172 * 1024, 634 * 1024, "both_low",
			"出口和隧道都低，分不清是节点波动还是转发，先同口径复测",
			"出口自测够快",
		},
		// 出口刚好等于地板：这才够格说「出口够快」，隧道只有 172 KB/s → 转发段。
		{"egress at floor", 10361 * 1024, 172 * 1024, good, "forward_slow", "", ""},
		// 地板下一字节：仍然是「都低」，不许指认转发段。
		{"egress just below floor", 10361 * 1024, 172 * 1024, good - 1, "both_low", "", ""},
	}
	for _, c := range cases {
		got, hint := selfcheckVerdict(c.upstream, c.tunnel, c.egress, "", false, false)
		if got != c.verdict {
			t.Fatalf("%s: verdict=%q，期望 %q（hint=%q）", c.name, got, c.verdict, hint)
		}
		if hint == "" {
			t.Fatalf("%s: hint 不能为空 —— 结论要能直接贴给用户看", c.name)
		}
		if c.wantHint != "" && !strings.Contains(hint, c.wantHint) {
			t.Fatalf("%s: hint 里缺 %q（拿到 %q）", c.name, c.wantHint, hint)
		}
		if c.notHint != "" && strings.Contains(hint, c.notHint) {
			t.Fatalf("%s: hint 不该出现 %q（拿到 %q）", c.name, c.notHint, hint)
		}
	}
}

// TestSelfcheckKBPerSec 钉住「0 不是 0KB/s」：日志里写着 0KB/s 会被读成
// 「测了，结果是 0」，而事实是「没测出来」。
func TestSelfcheckKBPerSec(t *testing.T) {
	if got := kbPerSec(0); got != "n/a" {
		t.Fatalf("0 应该写成 n/a，得到 %q", got)
	}
	if got := kbPerSec(-1); got != "n/a" {
		t.Fatalf("负数应该写成 n/a，得到 %q", got)
	}
	if got := kbPerSec(2048 * 1024); got != "2048KB/s" {
		t.Fatalf("2048 KB/s 写成 %q", got)
	}
}

// ── 0.2.182：首测被 DNS 拖住时不下判据 ─────────────────────────────────────

// TestSelfcheckRetryWorth 钉住「哪种首测失败值得等一拍重测」。
//
// 真机 0.2.181 原文（连接 8.9s 成功，自检在第 2 秒就跑了）：
//
//	[selfcheck] 隧道测速失败原因：proof.ovh.net → 没有收到数据（连接: dial tcp: lookup proof.ovh.net: i/o timeout）
//	             （DNS：宿主栈解析域名超时 —— 这条坏了时所有「用域名」的功能都会失败…）
//	[selfcheck] ep=8.6.112.173:2408 … tunnel=n/a verdict=tunnel_unreachable
//	[vpn] 出口实测速度 ≈1.9 MB/s（JP家宽40）        ← 同一条连接，30 秒后
func TestSelfcheckRetryWorth(t *testing.T) {
	yes := []string{
		"proof.ovh.net → 没有收到数据（连接: dial tcp: lookup proof.ovh.net: i/o timeout）（DNS：宿主栈解析域名超时 —— 这条坏了时所有「用域名」的功能都会失败，不只是测速；先用 1.1.1.1:443 这类字面 IP 验证隧道是否在转发）",
		"speed.cloudflare.com → lookup speed.cloudflare.com: i/o timeout",
		`Unable to resolve host "speed.cloudflare.com": No address associated with hostname`,
		// 0.2.219：真机 0.2.218 第四轮原文 —— 这次失败只说明测速没跑完，
		// 不是「隧道不转发」，直接判 tunnel_unreachable 会把人带去查一条没坏的路。
		"proof.ovh.net → 测速被取消",
	}
	// 0.2.224：目标侧/传输阶段失败（TLS、HTTP 状态、首字节超时、连接/请求/响应）
	// 也属于「这次没测成」，同样要重测一次再下判据。
	yes = append(yes,
		"proof.ovh.net → TLS context deadline exceeded",
		"proof.ovh.net → TLS 握手失败: remote error: tls: handshake failure",
		"speed.cloudflare.com → 没有收到数据（状态: HTTP 429）",
		"speed.cloudflare.com → 没有收到数据（状态: HTTP 502）",
		"proof.ovh.net → 首字节超时（等待 5s+2s）",
		"proof.ovh.net → 没有收到数据（连接: dial tcp 1.1.1.1:443: i/o timeout）",
		"proof.ovh.net → 没有收到数据（请求: broken pipe）",
		"proof.ovh.net → 没有收到数据（响应: EOF）",
	)
	for _, why := range yes {
		if !selfcheckRetryWorth(why) {
			t.Errorf("DNS/目标侧形状的首测失败应该重测一次：%q", why)
		}
	}
	no := []string{
		// 没有命中任何「可恢复」形状的失败：不重复空等。
		"预热后没有新数据（预热 600ms 收 4096 KB，采样窗 0 字节；流 4 条：活着 4，已结束 4）",
		"",
	}
	for _, why := range no {
		if selfcheckRetryWorth(why) {
			t.Errorf("这不是可恢复的诊断，不该重测：%q", why)
		}
	}
}

// TestSelfcheckDelayIsLongEnough 守「自检不许在刚连上那几秒跑」。
//
// 必读 §7 第 4 条从 0.2.176 起一直没做，代价就是 0.2.181 那一行
// `verdict=tunnel_unreachable` 旁边的 `出口实测速度 ≈1.9 MB/s`。
// 15 秒是「宿主机 DNS 切进隧道 + 首包 + TLS 慢启动」都过去的时间量级。
func TestSelfcheckDelayIsLongEnough(t *testing.T) {
	if selfcheckDelay < 15*time.Second {
		t.Fatalf("selfcheckDelay=%v 太短：刚连上时宿主栈 DNS 还没切进隧道，"+
			"会量出 tunnel_unreachable 的假阴性（0.2.181 真机 2s 判死、30s 量到 1.9MB/s）",
			selfcheckDelay)
	}
	if selfcheckRetryDelay <= 0 || selfcheckRetryDelay > 15*time.Second {
		t.Fatalf("selfcheckRetryDelay=%v 不合理：重测那一拍要够 DNS 切过来，又不能把结论拖太久",
			selfcheckRetryDelay)
	}
}

// ── 0.2.185：连着的会话里前置判死要触发重连 ────────────────────────────────

// TestFrontDeadShouldRecover 钉住「什么时候该因为前置判死而重连」。
//
// 0.2.184 真机原文（已连接状态下）：
//
//	[tunnel] [front] 内核自报前置重握手（第 6 次）… 摘掉端点 8.6.112.224:2408
//	[vpn]    测速流中断：Unable to resolve host "speed.cloudflare.com"（×6）
//	[selfcheck] … tunnel=n/a verdict=tunnel_unreachable
//	[tunnel] [front] 内核自报前置重握手（第 11 次）…
//
// 界面一直是「已连接」，用户只能自己点断开。
func TestFrontDeadShouldRecover(t *testing.T) {
	cases := []struct {
		state string
		vpn   bool
		want  bool
	}{
		{"connected", true, true},   // 这条会话正在用 → 必须重连
		{"connected", false, false}, // 系统 VPN 没起（排除自身等）→ 不掺和
		{"connecting", true, false}, // 正在连：本轮自己会换端点，别叠加一次重连
		{"stopping", true, false},
		{"idle", true, false},
		{"error", true, false},
		{"", false, false},
	}
	for _, c := range cases {
		if got := frontDeadShouldRecover(c.state, c.vpn); got != c.want {
			t.Errorf("state=%q vpn=%v：应为 %v，实际 %v", c.state, c.vpn, c.want, got)
		}
	}
}

// TestTunnelNeedsRemeasure 钉住「低样本要不要再量一次」（0.2.188）。
//
// 同一份日志里同一条链路的读数：63 / 300 / 439 / 1365 / 3060 / 3315 / 5311 KB/s。
// 单样本 4 条流抽到最差几秒，就会把一条好链路写成 forward_slow。
func TestTunnelNeedsRemeasure(t *testing.T) {
	half := int64(selfcheckGoodBps / 2)
	if tunnelNeedsRemeasure(0) {
		t.Fatal("0 说明没测到，走的是另一条判据（tunnel_unreachable），不该在这里重测")
	}
	if !tunnelNeedsRemeasure(half - 1) {
		t.Fatalf("低于地板一半（%d）应重测一次", half)
	}
	if tunnelNeedsRemeasure(half) {
		t.Fatalf("正好一半（%d）不该再花一次时间", half)
	}
	if tunnelNeedsRemeasure(selfcheckGoodBps * 2) {
		t.Fatal("远高于地板时不该重测")
	}
}

// TestSelfcheckTunnelDeadButEgressAlive 钉住 0.2.200 新增的一档提示。
//
// 真机 0.2.199（2026-12-15 14:0x）后两轮原文：
//
//	[engine] 出口测速（经 mixed-port 127.0.0.1:33725）≈1053 KB/s
//	[selfcheck] ep=8.6.112.222:2408 proto=awg egress=1053KB/s tunnel=n/a
//	            verdict=tunnel_unreachable hint=系统隧道测不出数据：
//	            先看连通性（测速端点被墙 / 隧道没转发），不是速度问题
//
// 但同一轮 mihomo 的 [TCP] 日志里，tun 侧（198.18.0.1）**0 条连接**，
// mixed-port 侧 13 条 —— 出口明明是通的，包没从 tun 交进内核。
// 那句 hint 会把排查方向引到「端点被墙」，所以必须分开说。
func TestSelfcheckTunnelDeadButEgressAlive(t *testing.T) {
	// 有出口基线：必须排除「端点被墙」这个解释，并指明 tun 没交包。
	verdict, hint := selfcheckVerdict(0, 0, 1053*1024, "", false, false)
	if verdict != "tunnel_unreachable" {
		t.Fatalf("verdict=%q，期望 tunnel_unreachable", verdict)
	}
	for _, want := range []string{"mixed-port", "1053KB/s", "tun", "不是测速端点被墙"} {
		if !strings.Contains(hint, want) {
			t.Fatalf("hint 里缺 %q（拿到 %q）", want, hint)
		}
	}

	// 没有出口基线时保持原话（这时「端点被墙」确实还是一种可能）。
	_, hint2 := selfcheckVerdict(0, 0, 0, "", false, false)
	if !strings.Contains(hint2, "测速端点被墙 / 隧道没转发") {
		t.Fatalf("没有出口基线时的原话被改了：%q", hint2)
	}
}

// TestSelfcheckRetryWorthStall 钉住 0.2.205 新增的一类重测理由。
//
// 真机 0.2.204 两轮报的都是「预热后没有新数据」，而同一时刻经 mixed-port 量到的
// 出口速度是 112 KB/s 与 **2616 KB/s** —— 后者显然不该判成「隧道不转发」。
// 那种情形的特征是「流都建立好了、就是没有新字节」，属于链路瞬时停住
// （双跳 TCP-in-TCP 遇上丢包时常见），等一拍多半能恢复。
//
// 但「对端把连接关了」（流全结束）是探测目标的问题，重测没有意义，
// 所以那条理由必须**不**触发重测 —— 否则每轮白等 18 秒。
func TestSelfcheckRetryWorthStall(t *testing.T) {
	cases := []struct {
		why  string
		want bool
	}{
		// 新增：通路停住 ⇒ 值得重测。
		{"通路停住：预热后没有新数据（预热 600ms 收 812 KB；4/4 条流还在等着数据，采样窗 0 字节）", true},
		// 对端结束（流全读完）⇒ 不重测，重测也是同一个目标。
		{"预热后没有新数据（预热 600ms 收 4096 KB，采样窗 0 字节；流 4 条：活着 4，已结束 4）", false},
		// 原有 DNS 类仍然重测。
		{"宿主栈解析域名超时", true},
		{"没有收到数据（连接: dial tcp: lookup proof.ovh.net: i/o timeout）", true},
		// 字面 IP 拨不通是隧道真没转发，不重测。
		{"dial tcp 1.1.1.1:443: i/o timeout", false},
		{"", false},
	}
	for _, c := range cases {
		if got := selfcheckRetryWorth(c.why); got != c.want {
			t.Fatalf("selfcheckRetryWorth(%q)=%v，期望 %v", c.why, got, c.want)
		}
	}
}

// TestSelfcheckRetryWorthCancelled 是 0.2.219 的独立合同（0.2.218 真机）。
//
//	[engine] 出口测速（经 mixed-port）≈194 KB/s
//	[selfcheck] 隧道测速失败原因：proof.ovh.net → 测速被取消
//	[selfcheck] … egress=194KB/s tunnel=n/a verdict=tunnel_unreachable
//
// 「取消」= 这次没测成，不是「隧道不转发」。必须重测一次再下结论。
func TestSelfcheckRetryWorthCancelled(t *testing.T) {
	for _, why := range []string{
		"proof.ovh.net → 测速被取消",
		"测速被取消",
		"speed.cloudflare.com → 测速被取消（deadline）",
	} {
		if !selfcheckRetryWorth(why) {
			t.Errorf("「测速被取消」必须重测一次，不许直接判 tunnel_unreachable：%q", why)
		}
	}
	// 没有任何可恢复形状的「全部流结束」仍然不许重测（那会白等 18 秒）。
	if selfcheckRetryWorth("预热后没有新数据（预热 600ms 收 4096 KB，采样窗 0 字节；流 4 条：活着 4，已结束 4）") {
		t.Error("对端已结束不是可恢复失败，不该重测")
	}
}

// ── 0.2.222：判据两侧必须同口径，回退必须说清时间差 ─────────────────────────

// TestSelfcheckProbeWindowsAligned 钉住「隧道测速与出口测速用同一对窗口」。
//
// 真机 0.2.221 的两个数是 634KB/s（出口，800ms 预热 + 2s 采样）和
// 172KB/s（隧道，600ms + 1.2s）。窗口不同就不是同一个量，拿它们比出来的
// forward_slow 不成立。现在两边都读 warp.SelfcheckProbeWindows()，
// 这里把这对数字钉死：谁要调窗口，就得同时面对判据和这条用例。
func TestSelfcheckProbeWindowsAligned(t *testing.T) {
	warmup, window := warp.SelfcheckProbeWindows()
	if warmup != 800*time.Millisecond {
		t.Fatalf("预热窗口 = %v，期望 800ms（与历史真机口径一致）", warmup)
	}
	if window != 2*time.Second {
		t.Fatalf("采样窗口 = %v，期望 2s（与历史真机口径一致）", window)
	}
}

// TestSelfcheckEgressAge 钉住「回退到 App 回传基线时能说出它多久以前量的」。
//
// [selfcheck] 在出口复测失败时会把时间差写进日志（见 runSelfcheck）。
// 时刻只挂在 session 上，不进 Snapshot —— 界面用不到，也不动给 Kotlin 的 JSON。
func TestSelfcheckEgressAge(t *testing.T) {
	s := newSession()
	if age := s.egressAge(); age != 0 {
		t.Fatalf("没测过时 egressAge 应为 0，得到 %v", age)
	}
	s.setEgressBps(634 * 1024)
	// 时钟分辨率可能让「立刻读」得到 0；等 1ms 让年龄可观察（语义不变）。
	time.Sleep(time.Millisecond)
	age := s.egressAge()
	if age <= 0 {
		t.Fatal("刚写入的出口读数必须有非零年龄")
	}
	if age > 2*time.Second {
		t.Fatalf("刚写入的读数年龄不该是 %v", age)
	}
	// 写 0 表示「这次没测到」：不许清掉已有基线，也不许把时刻刷新成现在。
	s.setEgressBps(0)
	if got := s.snapshot().EgressBps; got != 634*1024 {
		t.Fatalf("setEgressBps(0) 不该清掉基线，现在 %d", got)
	}
	time.Sleep(time.Millisecond)
	if s.egressAge() <= 0 {
		t.Fatal("setEgressBps(0) 不该把测量时刻清掉")
	}
	// 0.2.224：写 0 同时记下「本轮出口测速没拿到样本」，但旧基线仍保留。
	if !s.egressProbeFailedNow() {
		t.Fatal("setEgressBps(0) 应记下本轮出口测速失败/无样本")
	}
	s.setEgressBps(200 * 1024)
	if s.egressProbeFailedNow() {
		t.Fatal("setEgressBps(>0) 成功后应清掉失败标志")
	}
	// 新会话开始：上一轮的读数与时刻一起清掉，否则新连接会带着旧时间差。
	s.setExit("awg", "8.8.8.8:2408", "", "")
	if age := s.egressAge(); age != 0 {
		t.Fatalf("新会话开始时 egressAge 应归零，得到 %v", age)
	}
	if s.egressProbeFailedNow() {
		t.Fatal("新会话开始时出口测速失败标志应清掉")
	}
}

// ── 0.2.224：tunnel=n/a 的 hint 必须区分「目标侧失败」与「tun 没交包」 ─────────

// TestSelfcheckVerdictTargetSideFailure 钉住 0.2.223 RU 轮那条误报：
//
//	[engine] 出口测速（经 mixed-port …）没拿到数据：…状态: HTTP 429
//	[selfcheck] 隧道测速失败原因：proof.ovh.net → TLS context deadline exceeded
//	[selfcheck] … egress=567KB/s tunnel=n/a verdict=tunnel_unreachable
//
// 同一时刻 mihomo 明明有 `[TCP] 198.18.0.1:57400 --> proof.ovh.net:443 match
// Match using 订阅出口[openvpn-exit]`。旧判据只看「egress>0 且 tunnel<=0」，
// 把目标侧失败写成「tun 没把包交给内核」。
func TestSelfcheckVerdictTargetSideFailure(t *testing.T) {
	const why = "proof.ovh.net → TLS context deadline exceeded"
	// 出口基线很大、旧口径会判「tun 没交包」；但现在必须归到目标侧。
	verdict, hint := selfcheckVerdict(0, 0, 567*1024, why, false, false)
	if verdict != "tunnel_unreachable" {
		t.Fatalf("verdict=%q，期望 tunnel_unreachable（枚举保持不变）", verdict)
	}
	for _, want := range []string{"测速目标", "不可达", "不能据此判定 tun 未接管"} {
		if !strings.Contains(hint, want) {
			t.Fatalf("hint 缺 %q：%q", want, hint)
		}
	}
	for _, not := range []string{"tun 没把包交给内核", "出口本身是通的"} {
		if strings.Contains(hint, not) {
			t.Fatalf("目标侧失败不该断言 %q：%q", not, hint)
		}
	}

	// HTTP 429 / 首字节超时 / 连接失败也都是目标侧。
	for _, w := range []string{
		"speed.cloudflare.com → 没有收到数据（状态: HTTP 429）",
		"proof.ovh.net → 首字节超时（等待 5s+2s）",
		"proof.ovh.net → 没有收到数据（连接: dial tcp proof.ovh.net:443: i/o timeout）",
	} {
		if _, h := selfcheckVerdict(0, 0, 567*1024, w, false, false); !strings.Contains(h, "测速目标本轮不可达") {
			t.Fatalf("目标侧原因 %q 的 hint 不对：%q", w, h)
		}
	}
}

// TestSelfcheckVerdictEgressProbeFailed 钉住：本轮出口测速没样本时，不能拿
// 上一轮留下的旧 EgressBps 当「出口本身已证通」的证据。
func TestSelfcheckVerdictEgressProbeFailed(t *testing.T) {
	verdict, hint := selfcheckVerdict(0, 0, 567*1024, "", true, false)
	if verdict != "tunnel_unreachable" {
		t.Fatalf("verdict=%q，期望 tunnel_unreachable", verdict)
	}
	if !strings.Contains(hint, "本轮出口测速也没有拿到样本") {
		t.Fatalf("hint 应说明本轮出口没样本：%q", hint)
	}
	for _, not := range []string{"出口本身是通的", "tun 没把包交给内核"} {
		if strings.Contains(hint, not) {
			t.Fatalf("出口测速失败时不该断言 %q：%q", not, hint)
		}
	}
}

// TestSelfcheckVerdictRouteMatched 钉住：窗口内 mihomo 已有 tun→目标 的 [TCP]
// 匹配时，hint 必须说「tun→内核已交给出口」，而不是「tun 没接管」。
func TestSelfcheckVerdictRouteMatched(t *testing.T) {
	_, hint := selfcheckVerdict(0, 0, 0, "", false, true)
	if !strings.Contains(hint, "tun→内核已交给出口") {
		t.Fatalf("有路由匹配证据时的 hint 不对：%q", hint)
	}
	if strings.Contains(hint, "tun 没把包交给内核") {
		t.Fatalf("有路由匹配证据时不该说 tun 没交包：%q", hint)
	}
}

// TestWarpBackendNoteTCPMatch 钉住 mihomo 路由匹配证据的提取口径：
// 只认 tun 侧（198.18.0.1），不认 mixed-port（127.0.0.1）。
func TestWarpBackendNoteTCPMatch(t *testing.T) {
	var b warpBackend
	since := time.Now()
	b.noteMihomoTCPMatch("[mihomo] [TCP] 198.18.0.1:57400 --> proof.ovh.net:443 match Match using 订阅出口[openvpn-exit]")
	if !b.tcpMatchedSince([]string{"proof.ovh.net"}, since) {
		t.Fatal("tun 侧的 [TCP] 匹配应该被记录")
	}
	if b.tcpMatchedSince([]string{"speed.cloudflare.com"}, since) {
		t.Fatal("没匹配过的目标不该报告为已匹配")
	}
	// mixed-port 的记录不能算「tun 交给内核」。
	var b2 warpBackend
	b2.noteMihomoTCPMatch("[mihomo] [TCP] 127.0.0.1:57400 --> proof.ovh.net:443 match Match using 订阅出口[openvpn-exit]")
	if b2.tcpMatchedSince([]string{"proof.ovh.net"}, since) {
		t.Fatal("mixed-port 的匹配不是 tun 证据，不该记录")
	}
	// 窗口之前的不算。
	if b.tcpMatchedSince([]string{"proof.ovh.net"}, time.Now().Add(time.Second)) {
		t.Fatal("since 之后没有新匹配时不该命中旧记录")
	}
}

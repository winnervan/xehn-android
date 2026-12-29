package engine

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// Session states, as strings so gomobile can hand them straight to Kotlin and
// the UI can switch on them without a mapping table.
const (
	StateIdle       = "idle"
	StateConnecting = "connecting"
	StateConnected  = "connected"
	StateStopping   = "stopping"
	StateError      = "error"
)

// Snapshot is everything the UI needs to render one frame of the session. It is
// deliberately plain data: the Kotlin side copies it into Compose state and
// never holds a reference into Go.
//
// It reaches Kotlin as JSON (Engine.StatusJSON) rather than as a bound object,
// because gobind silently skips any method that takes or returns a struct by
// value - see the note on Engine.Connect.
type Snapshot struct {
	State    string `json:"state"`
	Proto    string `json:"proto"`
	Endpoint string `json:"endpoint"`
	ExitIP   string `json:"exitIP"`
	Country  string `json:"country"`
	Message  string `json:"message"`
	SinceMS  int64  `json:"sinceMS"`
	UptimeMS int64  `json:"uptimeMS"`

	// Data-plane facts the home screen shows next to the exit. They come from
	// the tun device itself, not from a proxy's statistics API (the desktop
	// client read them from mihomo's /traffic - there is no mihomo here).
	LatencyMS int64 `json:"latencyMS"`
	UpBps     int64 `json:"upBps"`
	DownBps   int64 `json:"downBps"`
	UpBytes   int64 `json:"upBytes"`
	DownBytes int64 `json:"downBytes"`

	// VPN is true only while the Android system VPN is really established. The
	// app must never say "connected" without it: a tunnel that nothing routes
	// into is indistinguishable from a broken one, which is exactly how this
	// looked before the VpnService path existed.
	VPN bool `json:"vpn"`

	// Egress 是最终出口的种类："" = 就是基础协议自己，psiphon / openvpn = 叠了
	// 第二跳。首页据此把协议标签显示成 "AWG·Psiphon" / "AWG·OpenVPN"。
	Egress string `json:"egress"`

	// ExitFallback 非空 = 用户要的住宅出口没起来，引擎降级成了纯 WARP（0.2.207）。
	// 目前只有 "warp" 一种取值。界面必须据此告警：这条连接出去的是 WARP 的
	// 104.28.x，**不是**家宽节点。见 Result.ExitFallback 的说明。
	ExitFallback string `json:"exitFallback,omitempty"`

	// AccountReset 表示「这次连接失败触发了本地 WARP 账号重置」（0.2.226）。
	// App 据此给一次 reset retry（不占 3 节点名额），只给一次。
	AccountReset bool `json:"accountReset,omitempty"`
	// 注册失败是所有候选共享的前置条件失败，不能靠换出口恢复。
	RegistrationFailed bool `json:"registrationFailed,omitempty"`
	// AccountResetCount 是本进程内账号重置的累计次数（0.2.226）。
	AccountResetCount int `json:"accountResetCount,omitempty"`

	// LocalSessionFailure 表示「这次连接失败是本地会话/socket 故障（旧 socket
	// 已关闭 / 网络不可达）」（0.2.226）。App 据此清 tun、重建连接，并不把这次
	// 失败算进节点名额。孤立 operation not permitted 不算（见 local_session_failure.go）。
	LocalSessionFailure bool `json:"localSessionFailure,omitempty"`

	// NeedRecover 表示「这个会话已经判定为死掉，等上层断开重连」。
	//
	// 引擎自己不做重连：tun 是 Kotlin 那边的 VpnService 建的，重连必须由它
	// 重新 establish。这里只把判断结果写进快照，由 WarpVpnService 的看门狗执行
	// 「断开 → 换端点 → 重连」。界面看到它就该提示正在重连。
	NeedRecover bool `json:"needRecover"`

	// Socks 是本地 SOCKS5 的真实监听地址（"" = 没开）。只在 StatusJSON 里填充：
	// 端口可能是内核临时分配的，界面必须读这个值，不能自己拼设置里的地址。
	Socks string `json:"socks,omitempty"`

	// 出口附加信息。订阅出口的数据面由 mihomo 接管，不经过 Engine.Connect，
	// 以前连上之后 ExitIP 一直是空字符串，首页就永远显示「获取中…」。
	// 连接成功后经 mixed-port 查询真实出口（IP / 属地 / 运营商 / 机房或家宽），
	// 由 Engine 的出口信息任务异步写进这里；ExitInfoState 区分「还在查 / 查到了 /
	// 查不到」，让界面能给出明确状态而不是一直转圈。
	ExitOrg       string `json:"exitOrg"`
	ExitType      string `json:"exitType"`
	ExitColo      string `json:"exitColo"`
	ExitInfoState string `json:"exitInfoState"` // "" | pending | ok | failed

	// Selfcheck 是连上约 15 秒后那条 [selfcheck] 的结论（"" = 还没跑完）：
	// ok / forward_slow / upstream_low / tunnel_slow_no_baseline /
	// tunnel_unreachable / egress_limited / both_low。
	//
	// both_low（0.2.222）是「出口和隧道都低于地板」那一档：两个数都低时分不出
	// 慢在节点还是慢在本机转发，界面给「先同口径复测」，不指向任何一台机器。
	//
	// 为什么塞进快照而不是只写日志：判据（docs/kb-index.md 那三条）是确定的，
	// 用户不该为了看一个结论去分享日志。首页读它显示一颗小胶囊就够；
	// 两个数字一起带出去，界面上能写「上游 15.3 MB/s · 隧道 0.6 MB/s」。
	Selfcheck       string `json:"selfcheck,omitempty"`
	SelfcheckDetail string `json:"selfcheckDetail,omitempty"`
	SelfUpKBps      int64  `json:"selfUpKBps,omitempty"`
	SelfTunKBps     int64  `json:"selfTunKBps,omitempty"`
	// SelfEgressKBps 是自检时**出口节点**的实测速度（KB/s，0 = 没有出口或没测到）。
	// 界面据此显示「出口 284 KB/s · 隧道 534 KB/s」，而不是拿一个 n/a 的上游凑数。
	SelfEgressKBps int64 `json:"selfEgressKBps,omitempty"`
	// SelfEgressKind 是自检时的出口种类（psiphon / openvpn / sub，"" = 没有出口）。
	// 有些出口（Psiphon / 订阅）不测速度，那时日志与界面至少要能说清「走的是哪种出口」，
	// 而不是打一个 `upstream=n/a` 让人以为没数据。
	SelfEgressKind string `json:"selfEgressKind,omitempty"`

	// ExitRelayNodeID 是**这条连接实际在转发的那个出口节点**的 ID（VPN Gate 节点
	// ID，如 `jp-133.32.1.84-1565`；空 = 不是原生 OpenVPN 出口 / 还没确认）。
	//
	// 为什么要单列一个字段（0.2.197）：OpenVPN 出口的三个候选（openvpn-exit /
	// ~1 / ~2）是**并行预热、谁先到用谁**，App 点选的 `node` 只是「打算用的那台」。
	// 备选中继跑赢时，这条链路的吞吐完全由它决定。真机 0.2.196 里三轮读数全记错：
	//
	//	本次第 1/3 个…… JP家宽18（133.32.130.81:9609）
	//	中继 jp-133.32.1.84-1565 预热通过（第 2 个候选先到）   ← 备选赢了
	//	出口 IP 已补全：133.32.1.84
	//	出口实测速度 ≈153 KB/s（JP家宽18）                     ← 记给了没转发的那台
	//
	// 记错的数字会活 6 小时并参与排序，把错误带进下一轮选点。
	//
	// **不用出口 IP 反查**：真机同一份日志里 fastest 的那一轮（≈3067 KB/s）三个
	// 出口信息查询全失败（`cdn-cgi/trace: EOF；ip-api: HTTP 502；ipinfo.io: EOF`），
	// 按 IP 归属就会把最好的样本丢掉。这个字段由 markNativeEgressReady 在
	// **数据面确认转发之后**写入，不依赖任何网络查询。
	ExitRelayNodeID string `json:"exitRelayNodeId,omitempty"`

	// EgressLeak 非空 = 出口校验失败：查回来的出口 IP 与本轮节点不一致
	// （回退到 WARP 或直连）。界面看到它必须告警并断开 —— 在「家宽出口」这个
	// 用途里，出去的不是那条家宽就等于没穿隧道。
	EgressLeak string `json:"egressLeak,omitempty"`

	// EgressBps 是**第二跳出口**（Psiphon / OpenVPN 节点 / 订阅节点）自己量到的
	// 吞吐（字节/秒，0 = 没测）。Kotlin 侧量完回传，见 Engine.SetEgressSpeed。
	//
	// 为什么自检必须知道它：0.2.121 真机上出现过
	//
	//	[selfcheck] upstream=10361KB/s tunnel=249KB/s verdict=forward_slow
	//	[vpn] 出口实测速度 ≈263 KB/s（JP家宽01）
	//
	// 上游 10 MB/s 是 **WARP 前置**的速度，而隧道里走的是「WARP → JP 节点」，
	// 那个节点本身只有 263 KB/s。拿前置去比隧道，结论就成了「本机转发慢、换节点
	// 无效」—— 完全反了：这条链的瓶颈就是出口节点，换节点才是正解。
	EgressBps int64 `json:"egressBps,omitempty"`
}

// session is the one piece of state the engine owns. It replaces the Windows
// client's "state.json + cross-process pid lease" model: on Android there is a
// single process, so a mutex is the whole concurrency story (see
// docs/porting-analysis.md, section 5).
type session struct {
	mu   sync.Mutex
	snap Snapshot
	log  []string
	// connGen 在每次「进入已连接」时 +1（0.2.227）。[selfcheck] 用它判断
	// 这次自检是否还属于同一个连接会话：同端点原地复位后旧 goroutine 不能
	// 把上一轮的结论写进新会话。
	connGen uint64
	// egressAt 是 EgressBps 的测量时刻（零值 = 没测过）。不放进 Snapshot：
	// 它只服务于 [selfcheck] 的日志（「这个数是多久以前量的」），界面用不到，
	// 也没必要动给 Kotlin 的 JSON 契约。
	egressAt time.Time
	// egressProbeFailed 表示「最近一次出口测速没有拿到样本」（0.2.224）。
	//
	// 真机 0.2.223 的 RU 轮：出口测速收到 HTTP 429、没有新读数，快照里
	// 还留着上一轮的 EgressBps=567KB/s；[selfcheck] 拿这个旧值当「出口本身
	// 已证通」的证据，把 tunnel=n/a 写成「tun 没把包交给内核」。本轮测速失败
	// 时旧基线只能当参考，不能再当判据依据。
	egressProbeFailed bool
	logSink           LogSink
}

// logRingMax 控制进程内 Go 日志缓冲容量（完整日志按滚动上限落盘在 VpnLog）。
const logRingMax = 500

func newSession() *session {
	return &session{snap: Snapshot{State: StateIdle, Message: "未连接"}}
}

func (s *session) snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.snap
	if out.SinceMS > 0 && out.State == StateConnected {
		out.UptimeMS = time.Since(time.UnixMilli(out.SinceMS)).Milliseconds()
	}
	return out
}

// transition moves the session and refuses the moves that would hide a bug:
// a stale goroutine from an abandoned connect must not be able to push the UI
// back into "connected" after the user already disconnected.
func (s *session) transition(to string, apply func(*Snapshot)) error {
	s.mu.Lock()
	from := s.snap.State
	if !canTransition(from, to) {
		s.mu.Unlock()
		return fmt.Errorf("session: 状态 %s 不能转到 %s", from, to)
	}
	s.snap.State = to
	if to == StateConnected {
		s.connGen++
	}
	if apply != nil {
		apply(&s.snap)
	}
	s.mu.Unlock()
	s.logf("[session] %s -> %s", from, to)
	return nil
}

// canTransition is the state machine. stopping may be entered from connecting
// because a user can cancel a connect, which is exactly what the Windows GUI
// could not do until the button click was wired to a per-connect context.
func canTransition(from, to string) bool {
	switch from {
	case StateIdle:
		return to == StateConnecting
	case StateConnecting:
		return to == StateConnected || to == StateStopping || to == StateError
	case StateConnected:
		return to == StateStopping || to == StateError
	case StateStopping:
		return to == StateIdle || to == StateError
	case StateError:
		// error → stopping：连接失败后用户点「断开」，或者上层收尾（换节点前
		// 先把这一轮关掉）。以前这里是 false，Disconnect 会写一行
		// `Disconnect: session: 状态 error 不能转到 stopping` —— 功能上能过
		// （随后 error → idle），但日志里那一行看着像 bug，每次失败都刷一条。
		return to == StateConnecting || to == StateIdle || to == StateStopping
	}
	return false
}

func (s *session) setExit(proto, endpoint, exitIP, country string) {
	s.mu.Lock()
	s.snap.Proto, s.snap.Endpoint, s.snap.ExitIP, s.snap.Country = proto, endpoint, exitIP, country
	s.snap.SinceMS = time.Now().UnixMilli()
	s.snap.Message = "已连接"
	// 新会话开始：上一轮的 [selfcheck] 结论必须清掉，否则首页把「上一条链路的判断」
	// 贴到新连接上 —— 换了节点，第一眼看到的就是错的结论。
	s.snap.Selfcheck, s.snap.SelfcheckDetail = "", ""
	s.snap.SelfUpKBps, s.snap.SelfTunKBps, s.snap.SelfEgressKBps = 0, 0, 0
	s.snap.SelfEgressKind = ""
	s.snap.EgressBps = 0
	s.egressAt = time.Time{}
	s.egressProbeFailed = false
	s.mu.Unlock()
}

// setEgress records which second hop terminates the session ("" = none).
func (s *session) setEgress(kind string) {
	s.mu.Lock()
	s.snap.Egress = kind
	s.mu.Unlock()
}

// setExitFallback 记录「住宅出口没起来、降级成了纯 WARP」（0.2.207）。
//
// 与 Egress 分开：Egress 会被清成 ""（出口胶囊随之消失），而光看它消失
// 分不出「用户本来就没选出口」和「出口挂了」。界面要用这个标记明说后者。
func (s *session) setExitFallback(reason string) {
	s.mu.Lock()
	s.snap.ExitFallback = reason
	s.mu.Unlock()
}

// setEgressBps 记录第二跳出口自己量到的吞吐（字节/秒，0 = 没测）。
func (s *session) setEgressBps(bps int64) {
	s.mu.Lock()
	if bps > 0 {
		s.snap.EgressBps = bps
		s.egressAt = time.Now()
		s.egressProbeFailed = false
	} else {
		// 0 表示「这次没测到」：保留旧基线（它仍是有用的参考），但记下
		// 本轮没有样本，[selfcheck] 不能再把它当成「出口已证通」。
		s.egressProbeFailed = true
	}
	s.mu.Unlock()
}

// egressProbeFailedNow 报告最近一次出口测速是否没有拿到样本（0.2.224）。
// 新会话开始（setExit）会清掉；setEgressBps(>0) 成功也会清掉。
func (s *session) egressProbeFailedNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.egressProbeFailed
}

// egressAge 返回「当前 EgressBps 是多久以前量的」（0 = 还没测过）。
//
// [selfcheck] 用它把「两个数不同时刻」写进日志（0.2.222）：出口测速在
// App 侧连上出口后就跑，而隧道测速要等到 15 秒后 —— 复测失败回退时，
// 读者必须看得出这两个数不是同一瞬间的。
func (s *session) egressAge() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap.EgressBps <= 0 || s.egressAt.IsZero() {
		return 0
	}
	return time.Since(s.egressAt)
}

// setSelfcheck 写入 [selfcheck] 的结论与两个数字（KB/s）。
func (s *session) setSelfcheck(verdict, detail string, upKBps, tunKBps, egressKBps int64, egressKind string) {
	s.mu.Lock()
	s.snap.Selfcheck = verdict
	s.snap.SelfcheckDetail = detail
	s.snap.SelfUpKBps = upKBps
	s.snap.SelfTunKBps = tunKBps
	s.snap.SelfEgressKBps = egressKBps
	s.snap.SelfEgressKind = egressKind
	s.mu.Unlock()
}

// setExitInfo writes the asynchronously probed exit details. It never resets
// SinceMS, so the uptime readout keeps counting.
func (s *session) setExitInfo(ip, country, org, kind, colo, state string) {
	s.mu.Lock()
	if ip != "" {
		s.snap.ExitIP = ip
	}
	if country != "" {
		s.snap.Country = country
	}
	s.snap.ExitOrg = org
	s.snap.ExitType = kind
	s.snap.ExitColo = colo
	s.snap.ExitInfoState = state
	s.mu.Unlock()
}

// setExitMeta 只补出口的附加信息（运营商 / 线路类型 / 边缘节点），不动 IP 与
// 属地：普通连接的 IP 以隧道自己的 /meta 探测为准，这里只是把「机房/商网」补上。
func (s *session) setExitMeta(org, kind, colo string) {
	s.mu.Lock()
	if org != "" {
		s.snap.ExitOrg = org
	}
	if kind != "" {
		s.snap.ExitType = kind
	}
	if colo != "" {
		s.snap.ExitColo = colo
	}
	if s.snap.ExitInfoState == "" || s.snap.ExitInfoState == "pending" {
		s.snap.ExitInfoState = "ok"
	}
	s.mu.Unlock()
}

// clearExitInfo drops the previous session's exit details so they cannot be
// displayed next to a new tunnel.
func (s *session) clearExitInfo() {
	s.mu.Lock()
	s.snap.ExitOrg, s.snap.ExitType, s.snap.ExitColo = "", "", ""
	s.snap.ExitInfoState = ""
	s.mu.Unlock()
}

// setExitInfoState only flips the probe status (pending/ok/failed).
func (s *session) setExitInfoState(state string) {
	s.mu.Lock()
	s.snap.ExitInfoState = state
	s.mu.Unlock()
}

// clearExit drops a connect result that must not be published (e.g. the state
// machine refused the transition to connected because the user cancelled).
func (s *session) clearExit() {
	s.mu.Lock()
	s.snap.ExitIP, s.snap.Country, s.snap.SinceMS = "", "", 0
	s.snap.Message = "未连接"
	s.snap.Egress = ""
	s.mu.Unlock()
}

func (s *session) setMessage(msg string) {
	s.mu.Lock()
	s.snap.Message = msg
	s.mu.Unlock()
}

// setStats records the sampler's latest numbers. Called every couple of seconds
// while connected, so it must stay cheap and never block the UI.
func (s *session) setStats(latencyMS, upBps, downBps, upBytes, downBytes int64) {
	s.mu.Lock()
	if latencyMS > 0 {
		s.snap.LatencyMS = latencyMS
	}
	s.snap.UpBps, s.snap.DownBps = upBps, downBps
	s.snap.UpBytes, s.snap.DownBytes = upBytes, downBytes
	s.mu.Unlock()
}

// setVPN records whether the system VPN is up. Kept separate from the session
// state machine on purpose: the state machine tracks the tunnel, this tracks
// the phone, and the UI needs both to tell "connected" from "connected and
// actually carrying this phone's traffic".
func (s *session) setVPN(up bool) {
	s.mu.Lock()
	s.snap.VPN = up
	s.mu.Unlock()
}

// markNeedsRecover 标记「会话已死，等上层重连」。
func (s *session) markNeedsRecover() {
	s.mu.Lock()
	s.snap.NeedRecover = true
	s.mu.Unlock()
}

// markLocalSessionFailure 标记「这次失败/中断属于本地会话失效」（0.2.227）。
// 已连接阶段的健康监护命中本地 socket/网络失效时，和 needRecover 一起置位，
// App 的看门狗据此走「本地失效快速重建」而不是「出口长时间无数据」。
func (s *session) markLocalSessionFailure() {
	s.mu.Lock()
	s.snap.LocalSessionFailure = true
	s.mu.Unlock()
}

// clearNeedsRecover 撤掉上面的标记（隧道自己恢复了，或者新一次连接开始了）。
func (s *session) clearNeedsRecover() {
	s.mu.Lock()
	s.snap.NeedRecover = false
	s.mu.Unlock()
}

// setSink installs the log callback the Kotlin service uses to push lines into
// the notification or a log screen. Written from the UI thread while the engine
// goroutine may be logging, hence the mutex.
func (s *session) setSink(sink LogSink) {
	s.mu.Lock()
	s.logSink = sink
	s.mu.Unlock()
}

// logf records one line and forwards it. It never blocks the caller on the
// sink: a slow Kotlin callback must not stall tunnel setup.
func (s *session) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	s.mu.Lock()
	s.log = append(s.log, line)
	if n := len(s.log); n > logRingMax {
		s.log = s.log[n-logRingMax:]
	}
	sink := s.logSink
	s.mu.Unlock()
	if sink != nil {
		sink.OnLog(line)
	}
}

func (s *session) logs() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.log, "\n")
}

package engine

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIsLocalSessionFailure(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"read udp 192.168.1.2:1234->8.6.112.1:2408: use of closed network connection", true},
		{"dial tcp: connect: network is unreachable", true},
		{"write udp ...: write: operation not permitted", false},
		{"出口在 20s 内没能开始转发: Timeout → http://1.1.1.1/", false},
		{"", false},
	}
	for _, c := range cases {
		if got := isLocalSessionFailure(c.msg); got != c.want {
			t.Fatalf("isLocalSessionFailure(%q) = %v，期望 %v", c.msg, got, c.want)
		}
	}
	if !isAmbiguousLocalFailure("write udp ...: operation not permitted") {
		t.Fatal("operation not permitted 应被识别为歧义本地错误")
	}
	if isAmbiguousLocalFailure("use of closed network connection") {
		t.Fatal("closed network 不该算歧义本地错误")
	}
}

func TestLocalSessionFailureVerdict(t *testing.T) {
	cases := []struct {
		msg         string
		windowHad   bool
		want        bool
		description string
	}{
		{"use of closed network connection", false, true, "closed network 单独成立"},
		{"network is unreachable", false, true, "unreachable 单独成立"},
		{"operation not permitted", false, false, "孤立 EPERM = 未判定"},
		{"operation not permitted", true, true, "同窗口有 closed/unreachable 证据才成立"},
		{"timeout", true, false, "普通超时不因此变成本地故障"},
	}
	for _, c := range cases {
		if got := localSessionFailureVerdict(c.msg, c.windowHad); got != c.want {
			t.Fatalf("%s：verdict(%q, %v) = %v，期望 %v", c.description, c.msg, c.windowHad, got, c.want)
		}
	}
}

func TestNodeFailureAllowedAndAccountBlocker(t *testing.T) {
	b := &warpBackend{}
	timeoutMsg := "出口在 20s 内没能开始转发: Timeout → http://1.1.1.1/"

	if !b.nodeFailureAllowed(timeoutMsg) {
		t.Fatal("没有任何本地证据时，普通预热超时应允许记节点失败")
	}
	if b.nodeFailureAllowed("read udp ...: use of closed network connection") {
		t.Fatal("closed network 不该记节点失败")
	}
	if b.nodeFailureAllowed("write udp ...: operation not permitted") {
		t.Fatal("孤立 operation not permitted 不该记节点失败")
	}

	// 本轮内见过确凿的本地失效日志后，连超时文本也不能记到节点头上。
	b.beginConnectAttempt()
	b.noteLocalFailureLine("[WG](warp-base) connection closed: read packet: read udp 192.168.1.2:1234->8.6.112.1:2408: use of closed network connection")
	conclusive, _ := b.LocalFailureEvidence()
	if !conclusive {
		t.Fatal("日志里的 closed network 应成为本轮证据")
	}
	if b.nodeFailureAllowed(timeoutMsg) {
		t.Fatal("本轮已有本地失效证据，超时文本不该记节点失败")
	}
	if !b.localFailureBlocksAccount(timeoutMsg) {
		t.Fatal("本轮已有本地失效证据，账号 streak 也不该 ++")
	}
	if !b.localFailureBlocksAccount("write udp ...: operation not permitted") {
		t.Fatal("孤立 EPERM 不该计账号 streak")
	}

	// 新一轮 Connect 必须清掉证据与上次的出口名。
	b.activeExitName = "openvpn-exit~2"
	b.beginConnectAttempt()
	if !b.nodeFailureAllowed(timeoutMsg) {
		t.Fatal("新一轮 beginConnectAttempt 应清掉上一轮证据")
	}
	if b.activeExitName != "" {
		t.Fatalf("beginConnectAttempt 未清 activeExitName：%q", b.activeExitName)
	}
}

func TestProbeKindClassifiesLocalFailures(t *testing.T) {
	if got := classifyProbeError("read udp [::]:52568: use of closed network connection: wait for soft reset"); got != probeKindLocal {
		t.Fatalf("closed network 应归 probeKindLocal，实际 %v", got)
	}
	if got := classifyProbeError("dial tcp: connect: network is unreachable"); got != probeKindLocal {
		t.Fatalf("network is unreachable 应归 probeKindLocal，实际 %v", got)
	}
	if got := classifyProbeError("write udp ...: operation not permitted"); got != probeKindOther {
		t.Fatalf("孤立 EPERM 应归未判定 probeKindOther，实际 %v", got)
	}
	if !isUnderlayFailure(errors.New("read udp [::]:52568: use of closed network connection")) {
		t.Fatal("本地失效应算「无节点结论」，探测路径不得写节点失败记忆")
	}
}

func TestStopPhaseClosedLinesIgnored(t *testing.T) {
	b := &warpBackend{}
	b.beginConnectAttempt() // 正常连接期：采集开启
	b.noteLocalFailureLine("[WG](warp-base) connection closed: read packet: read udp 1.2.3.4:1->8.6.112.1:2408: use of closed network connection")
	if conclusive, _ := b.LocalFailureEvidence(); !conclusive {
		t.Fatal("连接期内的 closed network 应被记录")
	}

	// 主动 Stop 之前先关采集：Stop 阶段旧出站关闭产生的同类日志不算本地失效。
	b.beginLocalFailureWindow()
	b.endLocalFailureWindow()
	b.noteLocalFailureLine("[OpenVPN](openvpn-exit~4) OpenVPN link closed while reading packet: read udp [::]:59211: use of closed network connection")
	if conclusive, _ := b.LocalFailureEvidence(); conclusive {
		t.Fatal("Stop 阶段的 closed network 不该被记为本地会话失效")
	}
}

func TestLiveLocalFailureConsumedOnce(t *testing.T) {
	b := &warpBackend{}
	b.beginConnectAttempt()
	if b.ConsumeLiveLocalFailure() {
		t.Fatal("还没有日志时不该有 live 标记")
	}
	b.noteLocalFailureLine("[WG](warp-base) peer - Failed to send data packets: dial udp 8.6.112.37:2408: connect: network is unreachable")
	if !b.ConsumeLiveLocalFailure() {
		t.Fatal("已连接会话内的 network is unreachable 应置 live 标记")
	}
	if b.ConsumeLiveLocalFailure() {
		t.Fatal("live 标记只能被消费一次")
	}
	// 0.2.228：同一次故障的多行日志在消费后不再重复置位（否则「正在重建」会
	// 被健康监护在会话切走前再打一遍，真机曾连续输出两次）。
	b.noteLocalFailureLine("[WG](warp-base) connection closed: read packet: read udp 1.2.3.4:1->8.6.112.1:2408: use of closed network connection")
	if b.ConsumeLiveLocalFailure() {
		t.Fatal("同一次已连接会话的后续本地失效日志不应再次触发 live 标记")
	}
	// 新连接成功进入已连接态前会 ResetLiveLocalFailure：新会话重新武装。
	b.ResetLiveLocalFailure()
	b.noteLocalFailureLine("[WG](warp-base) peer - Failed to send data packets: dial udp 8.6.112.37:2408: connect: network is unreachable")
	if !b.ConsumeLiveLocalFailure() {
		t.Fatal("新会话应重新武装 live 标记")
	}
	// operation not permitted 单独出现不置 live 标记（歧义，避免误触发快速重建）
	b.noteLocalFailureLine("write udp ...: write: operation not permitted")
	if b.ConsumeLiveLocalFailure() {
		t.Fatal("孤立 operation not permitted 不该置 live 标记")
	}
	// Stop 阶段（采集已关闭）同样不置 live
	b.endLocalFailureWindow()
	b.noteLocalFailureLine("[WG](warp-base) connection closed: read packet: read udp 1.2.3.4:1->8.6.112.1:2408: use of closed network connection")
	if b.ConsumeLiveLocalFailure() {
		t.Fatal("Stop 阶段的 closed 不该置 live 标记")
	}
}

func TestLocalRecoveryGraceSuppressesNodeMarks(t *testing.T) {
	b := &warpBackend{}
	b.beginConnectAttempt()
	timeoutMsg := "出口在 20s 内没能开始转发: Timeout → http://1.1.1.1/"
	if !b.nodeFailureAllowed(timeoutMsg) {
		t.Fatal("正常时期允许记节点失败")
	}
	b.mu.Lock()
	b.lastLocalFailureReset = time.Now()
	b.mu.Unlock()
	if !b.inLocalRecoveryGrace() {
		t.Fatal("复位后应处于恢复过渡期")
	}
	if b.nodeFailureAllowed(timeoutMsg) {
		t.Fatal("恢复过渡期内不该写节点失败记忆")
	}
	b.mu.Lock()
	b.lastLocalFailureReset = time.Now().Add(-localRecoveryGrace - time.Second)
	b.mu.Unlock()
	if b.inLocalRecoveryGrace() || !b.nodeFailureAllowed(timeoutMsg) {
		t.Fatal("过渡期过后应恢复正常记账")
	}
}

func TestRecoveryGraceWiring(t *testing.T) {
	src, err := os.ReadFile("egress_native_openvpn_connect.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "b.inLocalRecoveryGrace()") {
		t.Fatal("预热失败记账路径必须检查本地恢复过渡期")
	}
}

// TestRecoveryGraceCoversFirstAttempt 钉住 0.2.228：本地失效复位后的首次恢复
// 尝试可能跑 88s+（超过固定 30s 窗口），整次尝试期间都不写节点失败记忆；
// 尝试结束后恢复记账，且第二次 Connect 不再享受「首次尝试」待遇。
func TestRecoveryGraceCoversFirstAttempt(t *testing.T) {
	b := &warpBackend{}
	b.mu.Lock()
	b.lastLocalFailureReset = time.Now()
	b.recoveryAttemptPending = true
	b.mu.Unlock()
	timeoutMsg := "出口在 20s 内没能开始转发: Timeout → http://1.1.1.1/"

	b.beginConnectAttempt()
	// 模拟这次恢复尝试已经跑了 88s：固定 30s 窗口早已过期。
	b.mu.Lock()
	b.lastLocalFailureReset = time.Now().Add(-localRecoveryGrace - 58*time.Second)
	b.mu.Unlock()
	if !b.inLocalRecoveryGrace() {
		t.Fatal("首次恢复尝试进行中应始终处于恢复过渡期")
	}
	if b.nodeFailureAllowed(timeoutMsg) {
		t.Fatal("首次恢复尝试期间（超过 30s）也不该写节点失败记忆")
	}
	// 尝试结束（Connect 返回时清 active）。
	b.mu.Lock()
	b.recoveryAttemptActive = false
	b.mu.Unlock()
	if b.inLocalRecoveryGrace() {
		t.Fatal("首次恢复尝试结束后且固定窗口已过期，不应仍在过渡期")
	}
	if !b.nodeFailureAllowed(timeoutMsg) {
		t.Fatal("首次恢复尝试结束后应恢复正常记账")
	}
	// 第二次 Connect 不是首次恢复尝试：pending 已被消费。
	b.beginConnectAttempt()
	if b.inLocalRecoveryGrace() {
		t.Fatal("首次恢复尝试只覆盖复位后的第一次 Connect")
	}
}

// TestArmRecoveryAttemptFromConnectedMonitor 钉住 0.2.228：已连接断网（健康监护
// 命中）不经 Connect 失败复位，ArmRecoveryAttempt 必须在命中时布防，让下一次
// Connect 成为首次恢复尝试并覆盖整段尝试。
func TestArmRecoveryAttemptFromConnectedMonitor(t *testing.T) {
	b := &warpBackend{}
	b.ArmRecoveryAttempt()
	if !b.inLocalRecoveryGrace() {
		t.Fatal("布防后应处于恢复过渡期")
	}
	b.beginConnectAttempt()
	// 模拟恢复尝试持续超过固定 30s 窗口。
	b.mu.Lock()
	b.lastLocalFailureReset = time.Now().Add(-localRecoveryGrace - time.Minute)
	b.mu.Unlock()
	if !b.inLocalRecoveryGrace() {
		t.Fatal("布防后的首次恢复尝试全程都应处于过渡期")
	}
}

func TestConnectedLocalFailureWiring(t *testing.T) {
	src, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	for _, want := range []string{
		"wb.ConsumeLiveLocalFailure()",
		"已连接会话出现本地会话失效（旧 socket 已关闭 / 网络不可达），正在重建",
		"markLocalSessionFailure()",
		"markNeedsRecover()",
		"ArmRecoveryAttempt()",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("engine.go 缺 0.2.227 已连接本地失效接线：%s", want)
		}
	}
}

func TestEgressFailureDisarmsEvidenceBeforeStop(t *testing.T) {
	src, err := os.ReadFile("egress_native_warp_openvpn.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	disarm := strings.Index(text, "b.endLocalFailureWindow()")
	stop := strings.Index(text, "subout.StopBefore(")
	if disarm < 0 || stop < 0 {
		t.Fatal("egress_native_warp_openvpn.go 缺 endLocalFailureWindow 或 subout.Stop")
	}
	if disarm > stop {
		t.Fatal("必须在 subout.Stop() 之前调用 endLocalFailureWindow()")
	}
}

type resetFakeBackend struct {
	err         error
	resets      int
	bumpReset   bool
	conclusive  bool
	perm        bool
	resetCalls  int
	closedCalls int
}

func (f *resetFakeBackend) Connect(context.Context, Request, func(string)) (Result, error) {
	if f.bumpReset {
		f.resets++
	}
	return Result{}, f.err
}

func (f *resetFakeBackend) Close() error {
	f.closedCalls++
	return nil
}

func (f *resetFakeBackend) AccountResetCount() int { return f.resets }

func (f *resetFakeBackend) LocalFailureEvidence() (bool, bool) {
	return f.conclusive, f.perm
}

func (f *resetFakeBackend) ResetAfterLocalSessionFailure() { f.resetCalls++ }

type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *logRecorder) OnLog(line string) {
	r.mu.Lock()
	r.lines = append(r.lines, line)
	r.mu.Unlock()
}

func (r *logRecorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

func TestEngineLocalSessionFailureSnapshotAndReset(t *testing.T) {
	e := NewEngine(t.TempDir())
	rec := &logRecorder{}
	e.SetLogSink(rec)
	fb := &resetFakeBackend{
		err:        errors.New("connection closed: read packet: read udp 192.168.1.2:1234->8.6.112.1:2408: use of closed network connection"),
		conclusive: true,
	}
	e.setBackend(fb)

	if err := e.Connect("awg", "", false, false, 1280); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	s := waitState(t, e, StateError, 2*time.Second)
	if !s.LocalSessionFailure {
		t.Fatalf("快照应带 localSessionFailure=true：%+v", s)
	}
	if fb.resetCalls != 1 {
		t.Fatalf("本地会话失效应复位一次，实际 %d", fb.resetCalls)
	}
	if fb.closedCalls < 1 {
		t.Fatal("本地会话失效应关闭旧后端")
	}
	if !strings.Contains(rec.text(), "旧会话失效（本地 socket/网络不可达），正在重建") {
		t.Fatalf("缺少复位日志：\n%s", rec.text())
	}
}

func TestEngineAccountResetSignal(t *testing.T) {
	e := NewEngine(t.TempDir())
	fb := &resetFakeBackend{
		err:       errors.New("dial failed"),
		bumpReset: true,
	}
	e.setBackend(fb)

	if err := e.Connect("awg", "", false, false, 1280); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	s := waitState(t, e, StateError, 2*time.Second)
	if !s.AccountReset || s.AccountResetCount != 1 {
		t.Fatalf("快照应带账号重置信号：%+v", s)
	}
	if s.LocalSessionFailure {
		t.Fatal("普通失败不该被标成本地会话失效")
	}
}

func TestEngineIsolatedPermissionErrorIsAmbiguous(t *testing.T) {
	e := NewEngine(t.TempDir())
	rec := &logRecorder{}
	e.SetLogSink(rec)
	fb := &resetFakeBackend{
		err:  errors.New("write udp ...: write: operation not permitted"),
		perm: true,
	}
	e.setBackend(fb)

	if err := e.Connect("awg", "", false, false, 1280); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	s := waitState(t, e, StateError, 2*time.Second)
	if s.LocalSessionFailure {
		t.Fatal("孤立 operation not permitted 不该免节点名额")
	}
	if fb.resetCalls != 0 {
		t.Fatal("孤立 operation not permitted 不该触发本地会话复位")
	}
	if !strings.Contains(rec.text(), "operation not permitted") {
		t.Fatalf("缺少本地权限错误说明：\n%s", rec.text())
	}
}

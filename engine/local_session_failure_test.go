package engine

import (
	"context"
	"errors"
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

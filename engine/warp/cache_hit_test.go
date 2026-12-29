package warp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTunnel 只回答两层问题：握手成不成、隧道内出口验证过不过（后者由
// egressProbeStrictFn 注入）。它把每一次握手用到的端点按顺序记下来，
// 用例据此断言「上次成功端点是不是第一个被试的、失败后有没有继续完整试检」。
type fakeTunnel struct {
	mu       sync.Mutex
	tried    []string
	budgets  []time.Duration
	handOK   func(endpoint string) bool
	closed   bool
	handCall int
}

func (f *fakeTunnel) handshake(ctx context.Context, endpoint string, timeout time.Duration) bool {
	f.mu.Lock()
	f.tried = append(f.tried, endpoint)
	f.budgets = append(f.budgets, timeout)
	f.handCall++
	ok := f.handOK != nil && f.handOK(endpoint)
	f.mu.Unlock()
	return ok
}

func (f *fakeTunnel) ports() []int               { return nil }
func (f *fakeTunnel) attempts() int              { return 0 }
func (f *fakeTunnel) stack() *ipStack            { return nil }
func (f *fakeTunnel) counters() (uint64, uint64) { return 0, 0 }
func (f *fakeTunnel) Close()                     { f.closed = true }

func (f *fakeTunnel) triedEndpoints() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tried...)
}

// withFakeDial 用假隧道 + 假出口探针替换 dialWGTunnel 的两处外部依赖。
func withFakeDial(t *testing.T, ft *fakeTunnel, probe func(endpoint string) bool) *[]string {
	t.Helper()
	origNew := newTunnelForDial
	origProbe := egressProbeStrictFn
	t.Cleanup(func() {
		newTunnelForDial = origNew
		egressProbeStrictFn = origProbe
	})
	newTunnelForDial = func(protoRun) (tunnel, error) { return ft, nil }
	egressProbeStrictFn = func(ctx context.Context, tn tunnel, timeout time.Duration, strict bool) (string, string, bool) {
		f := ft
		f.mu.Lock()
		ep := ""
		if n := len(f.tried); n > 0 {
			ep = f.tried[n-1]
		}
		f.mu.Unlock()
		if probe != nil && !probe(ep) {
			return "", "隧道内 TCP 能连，但 HTTPS 没有任何响应", false
		}
		return "warp=on\nip=104.28.1.1\nloc=US\n", "", true
	}
	logs := &[]string{}
	return logs
}

func cacheHitOptions(cached string, logs *[]string) Options {
	return Options{
		Proto:            "awg",
		Ports:            []int{2408, 500},
		Sample:           2,
		Prefer:           cached,
		HandshakeTimeout: 1 * time.Second,
		VerifyTimeout:    1 * time.Second,
		Budget:           5 * time.Second,
		MinSpeedBps:      1_000_000,
		KnownBps:         map[string]int64{cached: 1},
		Report: func(s string) {
			*logs = append(*logs, s)
		},
	}
}

func reportContains(logs []string, sub string) bool {
	for _, l := range logs {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func reportLine(logs []string, sub string) string {
	for _, l := range logs {
		if strings.Contains(l, sub) {
			return l
		}
	}
	return ""
}

// 缓存命中：上次成功的端点第一个被握手，握手 + 出口验证一过就接受，
// 不再量速、不再试其它候选，日志里写明「缓存命中」。
func TestCachedEndpointIsTriedFirstAndUsedDirectly(t *testing.T) {
	cached := "162.159.193.10:2408"
	ft := &fakeTunnel{handOK: func(ep string) bool { return ep == cached }}
	logs := withFakeDial(t, ft, nil)

	run, err := protoRunFor("awg")
	if err != nil {
		t.Fatalf("protoRunFor: %v", err)
	}
	opts := cacheHitOptions(cached, logs)
	opts.HandshakeTimeout = 2500 * time.Millisecond
	opts.FastHandoff = true
	opts.Budget = 15 * time.Second
	s, err := dialWGTunnel(context.Background(), opts, run)
	if err != nil {
		t.Fatalf("缓存命中应直接连上，却失败：%v", err)
	}
	defer s.Close()

	if s.Endpoint != cached {
		t.Fatalf("应使用缓存端点 %s，实际 %s", cached, s.Endpoint)
	}
	tried := ft.triedEndpoints()
	if len(tried) != 1 || tried[0] != cached {
		t.Fatalf("应只试缓存端点一次（不等测速），实际握手顺序 %v", tried)
	}
	if reportContains(*logs, "低于") {
		t.Fatalf("缓存命中不应再量速/被速度地板拦下，日志：%v", *logs)
	}
	if !reportContains(*logs, "握手成功（实际预算 2.5s）") {
		t.Fatalf("成功日志也必须打印实际预算 2.5s：%v", *logs)
	}
	line := reportLine(*logs, "[耗时] WARP 试检")
	if line == "" || !strings.Contains(line, "缓存命中") {
		t.Fatalf("成功日志必须带「缓存命中」，实际：%q", line)
	}
	// 命中路径不该再走「完整试检」。
	if strings.Contains(line, "完整试检") {
		t.Fatalf("缓存命中行不应同时写完整试检：%q", line)
	}
}

// 缓存不通：先试缓存端点，握手失败后改走完整试检，第二个端点成功时应被接受，
// 且日志说明缓存端点不通。
func TestCachedEndpointMissFallsBackToFullScan(t *testing.T) {
	cached := "162.159.193.10:2408"
	ft := &fakeTunnel{handOK: func(ep string) bool { return ep != cached }}
	logs := withFakeDial(t, ft, nil)

	run, err := protoRunFor("awg")
	if err != nil {
		t.Fatalf("protoRunFor: %v", err)
	}
	opts := cacheHitOptions(cached, logs)
	opts.FastHandoff = true
	opts.HandshakeTimeout, opts.Budget = 2500*time.Millisecond, 5750*time.Millisecond
	s, err := dialWGTunnel(context.Background(), opts, run)
	if err != nil {
		t.Fatalf("缓存端点不通后应完整试检并成功：%v", err)
	}
	defer s.Close()
	if len(ft.budgets) < 2 || ft.budgets[0] != opts.HandshakeTimeout || ft.budgets[1] != opts.HandshakeTimeout {
		t.Fatalf("缓存和后备端点应各传入 2.5s，实际 %v", ft.budgets)
	}

	tried := ft.triedEndpoints()
	if len(tried) < 2 || tried[0] != cached {
		t.Fatalf("应先试缓存端点 %s，再试其它候选，实际顺序 %v", cached, tried)
	}
	if s.Endpoint == cached || s.Endpoint != tried[1] {
		t.Fatalf("应改用完整试检里的 %s，实际 %s", tried[1], s.Endpoint)
	}
	if !reportContains(*logs, "缓存命中端点") {
		t.Fatalf("缓存端点失败要有一条说明日志，实际：%v", *logs)
	}
	wantLog := "握手没完成（实际预算 2.5s，上限 2.5s）"
	if !reportContains(*logs, wantLog) {
		t.Fatalf("握手日志必须打印实际预算 2.5s，实际：%v", *logs)
	}
	if reportContains(*logs, "预算 3s") || reportContains(*logs, "上限 3s") {
		t.Fatalf("握手日志不应再出现 3s 预算：%v", *logs)
	}
	line := reportLine(*logs, "[耗时] WARP 试检")
	if !strings.Contains(line, "完整试检") || strings.Contains(line, "缓存命中") {
		t.Fatalf("改走完整试检后耗时行应写「完整试检」，实际：%q", line)
	}
}

// 缓存端点握手成功但出口验证不过：也要继续完整试检，不能报成功。
func TestCachedEndpointDeadDataPlaneFallsBackToFullScan(t *testing.T) {
	cached := "162.159.193.10:2408"
	ft := &fakeTunnel{handOK: func(ep string) bool { return true }}
	logs := withFakeDial(t, ft, func(ep string) bool { return ep != cached })

	run, err := protoRunFor("awg")
	if err != nil {
		t.Fatalf("protoRunFor: %v", err)
	}
	s, err := dialWGTunnel(context.Background(), cacheHitOptions(cached, logs), run)
	if err != nil {
		t.Fatalf("缓存端点数据面不通后应完整试检并成功：%v", err)
	}
	defer s.Close()

	tried := ft.triedEndpoints()
	if len(tried) < 2 || tried[0] != cached {
		t.Fatalf("应先试缓存端点再试其它候选，实际顺序 %v", tried)
	}
	if s.Endpoint == cached {
		t.Fatalf("数据面不通的缓存端点不能被接受")
	}
	if !reportContains(*logs, "数据面不通") {
		t.Fatalf("应记录缓存端点数据面不通，实际：%v", *logs)
	}
}

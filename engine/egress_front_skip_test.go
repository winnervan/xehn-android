package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// shortWindowController 起一个假控制器：任何 /delay 立刻回 504（mihomo 的「没测出延迟」）。
func shortWindowController(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("解析测试服务器地址: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("解析测试服务器端口: %v", err)
	}
	return port
}

// TestHandoffSkipsDoomedProbeInShortWindow 钉住 0.2.247 真机 #2/#3：
// 就绪等待用满窗口后只剩一点合并窗，仍发一个注定超时的探测，白丢时间才轮到心跳。
// 规则：剩余窗口不足 1200ms 时直接跳过第 1 次探测进心跳（0.2.249 合并窗 3s）。
func TestHandoffSkipsDoomedProbeInShortWindow(t *testing.T) {
	port := shortWindowController(t)
	var lines []string
	report := func(s string) { lines = append(lines, s) }

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	// 模拟就绪等待用掉 2.2s：firstDeadline 是 3s，剩 ~0.8s < 1200ms。
	waitReady := func(context.Context) int {
		time.Sleep(2200 * time.Millisecond)
		return 0
	}
	err := probeWarpBaseDataPlane(ctx, port, nil, waitReady, report)
	if err == nil || !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("应返回「前置交接后数据面不通」，实际 %v", err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "跳过这次注定超时的探测") {
		t.Fatalf("应跳过第 1 次注定超时的探测，实际日志：%s", joined)
	}
	// i=1 被跳过 → 只剩 i=2、3 两次真探测。
	if !strings.Contains(joined, "探测 2 次") {
		t.Fatalf("跳过之后应只探测 2 次，实际日志：%s", joined)
	}
}

// TestHandoffKeepsProbeWhenWindowEnough 钉住反方向：窗口还够（>=1200ms）时
// 第 1 次探测照常发出，不能把「跳过」写成「永远不探」。
func TestHandoffKeepsProbeWhenWindowEnough(t *testing.T) {
	port := shortWindowController(t)
	var lines []string
	report := func(s string) { lines = append(lines, s) }

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	// 就绪等待只花 0.8s：剩 ~2.2s >= 1200ms，应照常探测 3 次。
	waitReady := func(context.Context) int {
		time.Sleep(800 * time.Millisecond)
		return 0
	}
	err := probeWarpBaseDataPlane(ctx, port, nil, waitReady, report)
	if err == nil || !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("应返回「前置交接后数据面不通」，实际 %v", err)
	}
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "跳过这次注定超时的探测") {
		t.Fatalf("窗口够时不该跳过第 1 次探测：%s", joined)
	}
	if !strings.Contains(joined, "探测 3 次") {
		t.Fatalf("窗口够时应探测 3 次，实际日志：%s", joined)
	}
}

// TestHandoffSkipMessageWhenNoProbeAttempted 钉住 0.2.249 P2：一次探测都没发过
// （attempts==0，就绪等待用满窗口后直接进心跳）时，错误文案要写「就绪等待超时」，
// 不能写成「第 1 次探测超时」——看日志的人会去找一次不存在的探测。
func TestHandoffSkipMessageWhenNoProbeAttempted(t *testing.T) {
	port := shortWindowController(t)
	var lines []string
	report := func(s string) { lines = append(lines, s) }

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	// 就绪等待吃满整个合并窗（3s）→ i=1 直接跳过；随后主动心跳也失败。
	waitReady := func(context.Context) int {
		time.Sleep(3200 * time.Millisecond)
		return 0
	}
	fw := newFrontWatch(report)
	err := probeWarpBaseDataPlane(ctx, port, fw, waitReady, report)
	if err == nil || !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("应返回「前置交接后数据面不通」，实际 %v", err)
	}
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "第 1 次探测超时") {
		t.Fatalf("attempts==0 时不该写「第 1 次探测超时」：%s", joined)
	}
	if !strings.Contains(err.Error(), "就绪等待超时") {
		t.Fatalf("attempts==0 的失败原因应为「就绪等待超时」，实际：%v", err)
	}
}

// TestWarpBaseReadyWindowFitsColdHandshake 钉住 0.2.249 P1 的取值：单次预算与
// 就绪窗都要 ≥3s，且单次预算不能小于窗口（否则窗口内会被掐断重发）。
func TestWarpBaseReadyWindowFitsColdHandshake(t *testing.T) {
	if warpBaseReadyWindow < 3*time.Second {
		t.Fatalf("就绪等待窗 %v 太短（0.2.249 要求 ≥3s）", warpBaseReadyWindow)
	}
	if waitWarpBaseReadyPerTryMs < 3000 {
		t.Fatalf("单次就绪探测预算 %dms 太短（0.2.249 要求 ≥3000ms）", waitWarpBaseReadyPerTryMs)
	}
	if time.Duration(waitWarpBaseReadyPerTryMs)*time.Millisecond < warpBaseReadyWindow {
		t.Fatalf("单次预算 %dms 小于窗口 %v：窗口内会被掐断重发",
			waitWarpBaseReadyPerTryMs, warpBaseReadyWindow)
	}
	if frontProbeTimeoutMs < 3000 {
		t.Fatalf("合并窗 %dms 太短（0.2.249 要求 ≥3000ms）", frontProbeTimeoutMs)
	}
}

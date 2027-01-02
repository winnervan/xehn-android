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
// 就绪等待 2s 失败后，合并窗只剩 ~499ms，仍发了一个注定超时的 ~399ms 探测，
// 白丢 400ms 才轮到主动心跳（161/173ms）放行。
// 现在剩余窗口不足 1200ms 时直接跳过第 1 次探测进心跳。
func TestHandoffSkipsDoomedProbeInShortWindow(t *testing.T) {
	port := shortWindowController(t)
	var lines []string
	report := func(s string) { lines = append(lines, s) }

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	// 模拟就绪等待吃满 1.5s：firstDeadline 是 2.5s，剩 ~1.0s < 1200ms。
	waitReady := func(context.Context) int {
		time.Sleep(1500 * time.Millisecond)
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
	// 就绪等待只花 0.8s：剩 ~1.7s >= 1200ms，应照常探测 3 次。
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

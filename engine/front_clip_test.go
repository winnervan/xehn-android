package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// delayServer 起一个假控制器：每个 /delay 请求睡 sleep 后回 504（mihomo 的「没测出延迟」）。
func delayServer(t *testing.T, sleep time.Duration) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sleep > 0 {
			time.Sleep(sleep)
		}
		w.WriteHeader(http.StatusGatewayTimeout)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": "Timeout"})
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

// TestProbeNowClippedTimeoutIsUnknown 钉住 0.2.244 真机回归。
//
// 给 probeNow 的预算比探测自己的预算短时，ProbeProxyDelayContext 会把 /delay 的
// timeout 裁短（留 100ms 余量），内核回的 504 只说明**我们给的时间不够**。
// 0.2.244 初版因此把 11 次心跳判成「前置不通」并摘端点（5/5 → 3/5）。
// 这种结果只能是 Unknown，也不能计入心跳成败。
func TestProbeNowClippedTimeoutIsUnknown(t *testing.T) {
	port := delayServer(t, 120*time.Millisecond)
	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	state, hbMS := w.probeNow(ctx, port)
	if state != frontProbeUnknown {
		t.Fatalf("预算被裁短时不能判死/判通，实际 %v", state)
	}
	if hbMS <= 0 {
		t.Fatalf("心跳耗时应带出来，实际 %d", hbMS)
	}
	if w.ok != 0 || w.fail != 0 {
		t.Fatalf("被裁切超时不计入心跳成败，实际 ok=%d fail=%d", w.ok, w.fail)
	}
	if w.clipped != 1 {
		t.Fatalf("应记 1 次被裁切超时，实际 %d", w.clipped)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "被裁切超时") {
		t.Fatalf("应打一行说明这次没测出结论，实际 %q", joined)
	}
	if !strings.Contains(w.summary(), "预算被裁短") {
		t.Fatalf("小结应写明被裁短的次数，实际 %q", w.summary())
	}
}

// TestProbeNowUnclippedFailureIsStillDead 钉住反方向：预算够（>= frontHeartbeatTimeout
// + 100ms）时同样一个 504 仍然判死 —— 回归修复不能把「真不通」也放过。
func TestProbeNowUnclippedFailureIsStillDead(t *testing.T) {
	port := delayServer(t, 0)
	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })

	state, _ := w.probeNow(context.Background(), port)
	if state != frontProbeDead {
		t.Fatalf("预算充足时的 504 仍应判死，实际 %v", state)
	}
	if w.fail != 1 || w.clipped != 0 {
		t.Fatalf("应记 1 次心跳失败、0 次被裁切，实际 fail=%d clipped=%d", w.fail, w.clipped)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "前置心跳") {
		t.Fatalf("应打心跳失败行，实际 %q", strings.Join(lines, "\n"))
	}
}

// TestFrontProbeNowBudgetCoversHeartbeat 钉住预算取值本身：0.2.244 真机回归
// （1500ms 被裁成 1400ms → 11 次误杀）后，主动心跳的预算必须比探测自己的
// frontHeartbeatTimeout 多出余量，否则那次探测总会被裁短。
func TestFrontProbeNowBudgetCoversHeartbeat(t *testing.T) {
	if frontProbeNowTimeout < frontHeartbeatTimeout+100 {
		t.Fatalf("主动心跳预算 %dms 必须 >= frontHeartbeatTimeout(%dms)+100ms 余量",
			frontProbeNowTimeout, frontHeartbeatTimeout)
	}
	// 0.2.244 真机：冷启握手 1.5–1.7s，成功样本的就绪等待 1700–1731ms。
	if frontHeartbeatTimeout < 2000 {
		t.Fatalf("心跳探测预算 %dms 装不下冷启握手（1.5–1.7s）", frontHeartbeatTimeout)
	}
}

package engine

// 0.2.232：出口校验的两条新契约（用户原文）：
//
//	「出口校验与隧道建立并行，校验超时 1s，超时先放行连接、后台补校验，
//	  校验发现出口等于 WARP/直连才熔断」
//
// 这里用 httptest 假控制器 + 可替换的 trace 钩子跑真实的
// verifyNativeOpenVPNEgress，钉住三件事：
//  1. 快判 1s 拿不到结论 → 先放行（连接不等那 2s 的 trace），日志有「先放行」；
//  2. 快判发现 warp=on → 熔断这条候选，继续用下一条；
//  3. 放行之后后台 trace 发现 warp=on → subEgressLeak 被写进快照（App 熔断）。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/subout"
)

// newVerifyTestAPI 起一个只实现 delay / 切组两个接口的假控制器。
func newVerifyTestAPI(t *testing.T, fast map[string]time.Duration) (int, *[]string, func()) {
	t.Helper()
	var (
		mu       sync.Mutex
		switched []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/delay"):
			name, _ := url.PathUnescape(strings.TrimSuffix(strings.TrimPrefix(p, "/proxies/"), "/delay"))
			if d, ok := fast[name]; ok {
				if d > 0 {
					time.Sleep(d)
				}
				_ = json.NewEncoder(w).Encode(map[string]int{"delay": 50})
				return
			}
			w.WriteHeader(http.StatusGatewayTimeout)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Timeout"})
		case strings.HasPrefix(p, "/proxies/"):
			body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
			var payload struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(body, &payload)
			mu.Lock()
			switched = append(switched, payload.Name)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse httptest url: %v", err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host: %v", err)
	}
	port, _ := strconv.Atoi(portStr)
	return port, &switched, srv.Close
}

func TestEgressQuickVerifyTimeoutReleasesThenFusesOnlyOnLeak(t *testing.T) {
	apiPort, _, closeSrv := newVerifyTestAPI(t, map[string]time.Duration{
		"warp-base":    0,
		"openvpn-exit": 0,
	})
	defer closeSrv()
	mixedPort := apiPort + 1

	traceFn := func(_ int, timeout time.Duration) (subout.TraceInfo, error) {
		if timeout <= time.Second {
			// 快判：比 1s 预算慢得多才回来 → 必然超时
			time.Sleep(2 * time.Second)
			return subout.TraceInfo{}, context.DeadlineExceeded
		}
		// 后台补校验：出口正常（与节点同 IP）
		return subout.TraceInfo{IP: "1.2.3.4", Country: "JP", Warp: "off"}, nil
	}

	b := &warpBackend{}
	b.egressTraceFn = traceFn
	b.mu.Lock()
	b.subPorts = &subPorts{api: apiPort, mixed: mixedPort, group: "订阅出口"}
	b.mu.Unlock()
	cands := &nativeEgressCandidates{NodeIDs: []string{"jp-1.2.3.4-1111"}}
	var (
		lineMu sync.Mutex
		lines  []string
	)
	report := func(s string) {
		lineMu.Lock()
		lines = append(lines, s)
		lineMu.Unlock()
	}

	start := time.Now()
	verr := b.verifyNativeOpenVPNEgress(context.Background(), apiPort, mixedPort, cands, nil, nil, report)
	elapsed := time.Since(start)
	if verr != nil {
		t.Fatalf("1s 超时应当先放行连接，实际报错：%v", verr)
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("等了 %s：出口校验没有在 1s 超时后放行", elapsed)
	}
	lineMu.Lock()
	text := strings.Join(lines, "\n")
	lineMu.Unlock()
	for _, want := range []string{
		"[耗时] 候选握手 ",
		"[耗时] 出口校验 ",
		"出口校验异步（连接后后台复核）",
		"改为异步（连接不等待；后台确认回退到 WARP/直连才熔断）",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("日志缺 %q：\n%s", want, text)
		}
	}
	// 后台 trace 正常 → 不该出现泄漏标记
	time.Sleep(150 * time.Millisecond)
	if got := b.egressLeak(); got != "" {
		t.Fatalf("出口正常却写了泄漏标记：%q", got)
	}
}

// 0.2.240：出口校验改异步后，连接期不再用 1s 快判否决候选；warp=on 这类
// 回退信号由 markNativeEgressReady 的后台 trace 补校验写入 egressLeak。
func TestEgressAsyncVerifyLeakFusesAfterConnect(t *testing.T) {
	apiPort, _, closeSrv := newVerifyTestAPI(t, map[string]time.Duration{
		"warp-base":    0,
		"openvpn-exit": 0,
	})
	defer closeSrv()
	mixedPort := apiPort + 1

	traceFn := func(_ int, _ time.Duration) (subout.TraceInfo, error) {
		return subout.TraceInfo{IP: "104.28.1.1", Country: "CN", Warp: "on"}, nil
	}

	b := &warpBackend{}
	b.egressTraceFn = traceFn
	b.mu.Lock()
	b.subPorts = &subPorts{api: apiPort, mixed: mixedPort, group: "订阅出口"}
	b.mu.Unlock()
	cands := &nativeEgressCandidates{NodeIDs: []string{
		"jp-1.1.1.1-1111",
		"jp-2.2.2.2-2222",
	}}
	verr := b.verifyNativeOpenVPNEgress(context.Background(), apiPort, mixedPort, cands, nil, nil,
		func(string) {})
	if verr != nil {
		t.Fatalf("连接期不等待出口 trace，应当先放行连接，实际报错：%v", verr)
	}
	b.mu.Lock()
	got := b.subExitNodeID
	b.mu.Unlock()
	if got != "jp-1.1.1.1-1111" {
		t.Fatalf("应先用第一条候选，实际 %q", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b.egressLeak() != "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("后台补校验发现 warp=on 后必须写 egressLeak（App 熔断信号），实际为空")
}

func TestEgressBackgroundVerifyLeakSetsFuseSignal(t *testing.T) {
	apiPort, _, closeSrv := newVerifyTestAPI(t, map[string]time.Duration{
		"warp-base":    0,
		"openvpn-exit": 0,
	})
	defer closeSrv()
	mixedPort := apiPort + 1

	traceFn := func(_ int, timeout time.Duration) (subout.TraceInfo, error) {
		if timeout <= time.Second {
			// 快判超时 → 先放行
			time.Sleep(1500 * time.Millisecond)
			return subout.TraceInfo{}, context.DeadlineExceeded
		}
		// 后台补校验：出口其实是 WARP
		return subout.TraceInfo{IP: "104.28.1.1", Country: "CN", Warp: "on"}, nil
	}

	b := &warpBackend{}
	b.egressTraceFn = traceFn
	b.mu.Lock()
	b.subPorts = &subPorts{api: apiPort, mixed: mixedPort, group: "订阅出口"}
	b.mu.Unlock()
	cands := &nativeEgressCandidates{NodeIDs: []string{"jp-1.1.1.1-1111"}}
	verr := b.verifyNativeOpenVPNEgress(context.Background(), apiPort, mixedPort, cands, nil, nil,
		func(string) {})
	if verr != nil {
		t.Fatalf("快判超时应先放行，实际报错：%v", verr)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b.egressLeak() != "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("后台补校验发现 warp=on 后必须写 egressLeak（App 熔断信号），实际为空")
}

func TestWARPEgressHandshakeTimeoutIs2500ms(t *testing.T) {
	if nativeWARPHandshakeTimeout != 2500*time.Millisecond {
		t.Fatalf("WARP 前置握手超时 = %s，需求是 2.5s（0.2.232）", nativeWARPHandshakeTimeout)
	}
	if nativeWARPHandshakeTimeoutCold != 3500*time.Millisecond {
		t.Fatalf("冷启动 WARP 前置握手超时 = %s，需求是 3.5s（0.2.239）", nativeWARPHandshakeTimeoutCold)
	}
	src := readEngineFile(t, "egress_native_warp_openvpn.go")
	for _, want := range []string{
		"HandshakeTimeout: handshakeTimeout",
		"handshakeTimeout = nativeWARPHandshakeTimeoutCold",
		"MinSpeedBps: 0,",
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("warp.Dial 接线缺少 %q：改了常量但没接上线", want)
		}
	}
}

// 0.2.240（审计 P0）：前置探测窗口用尽必须包成 errWarpBaseNoDataPlane，
// 否则调用方既不摘端点也不换端点重试（真机：第 2 次点击 7.5s 烧完直接失败）。
func TestFrontProbeTimeoutWrapsNoDataPlane(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := probeWarpBaseDataPlane(ctx, 1, nil, func(context.Context) int {
		<-ctx.Done()
		return 0
	}, func(string) {})
	if err == nil {
		t.Fatal("探测窗口用尽后必须报错")
	}
	if !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("必须能被 errors.Is 认成 errWarpBaseNoDataPlane（上层靠它摘端点/换端点重试）：%v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时原因不能丢（errors.Is 仍需认得出 DeadlineExceeded）：%v", err)
	}
}

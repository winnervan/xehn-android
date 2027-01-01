package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/subout"
)

// 控制器即使已经响应了头部，卡在读 body 也必须被整轮的 deadline 中断。
func TestNativeRoundCancelsBlockedController(t *testing.T) {
	for _, stage := range []string{"controller", "ready", "handoff", "heartbeat", "warmup", "switch"} {
		t.Run(stage, func(t *testing.T) {
			stop := make(chan struct{})
			closed := make(chan struct{}, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// 与真实控制器一样读完切换 PUT，net/http 才会监听连接的关闭。
				_, _ = io.Copy(io.Discard, r.Body)
				if stage != "controller" && stage != "switch" {
					ms, _ := strconv.Atoi(r.URL.Query().Get("timeout"))
					if ms <= 0 || ms > 250 {
						t.Errorf("内核 timeout 未按余量截断: %d", ms)
					}
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
					closed <- struct{}{}
				case <-stop:
				}
			}))
			defer srv.Close()
			defer close(stop)
			port := srv.Listener.Addr().(*net.TCPAddr).Port
			parent, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()
			ctx, done := nativeRoundContext(parent)
			defer done()
			report := func(string) {}
			b := &warpBackend{}
			start := time.Now()
			switch stage {
			case "controller":
				if waitControllerContext(ctx, port, 5*time.Second) {
					t.Fatal("挂起的控制器不应就绪")
				}
			case "ready":
				b.waitWarpBaseReady(ctx, port, report)
			case "handoff":
				if err := probeWarpBaseDataPlane(ctx, port, nil, nil, report); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("未保留外层超时: %v", err)
				}
			case "heartbeat":
				newFrontWatch(report).probeNow(ctx, port)
			case "warmup":
				_, _ = b.warmupNativeViaAPI(ctx, port, "exit", "fixture", 8*time.Second, report)
			case "switch":
				if err := b.switchNativeEgressExit(ctx, port, "exit"); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("切出口: %v", err)
				}
			}
			if elapsed := time.Since(start); elapsed > time.Second || ctx.Err() == nil {
				t.Fatalf("未按父级截止时间退出: %s, %v", elapsed, ctx.Err())
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("请求仍挂在控制器上")
			}
		})
	}
}

func TestNativeRoundHardDeadline(t *testing.T) {
	start := time.Now()
	ctx, cancel := nativeRoundContext(context.Background())
	defer cancel()
	deadline, _ := ctx.Deadline()
	// 0.2.239：无缓存端点时按冷启动 26s 给预算（缓存命中仍是 15s）。
	if d := deadline.Sub(start); d < 25*time.Second || d > 25_600*time.Millisecond {
		t.Fatalf("未给 26s 冷启动整轮保留收尾时间: %v", d)
	}
	cachedStart := time.Now()
	cached, stopCached := nativeRoundContextFor(context.Background(), false)
	defer stopCached()
	if d, _ := cached.Deadline(); d.Sub(cachedStart) < 14_400*time.Millisecond || d.Sub(cachedStart) > 14_600*time.Millisecond {
		t.Fatalf("缓存命中的整轮预算应保持 15s（留 500ms 收尾）: %v", d.Sub(cachedStart))
	}
	// 模拟账号已用去部分预算；再次进入连接函数不能刷新截止时间。
	inner, stop := nativeRoundContext(ctx)
	defer stop()
	if d, _ := inner.Deadline(); !d.Equal(deadline) {
		t.Fatal("子阶段重置了整轮预算")
	}
}

// 回放 0.2.234 的缓存试检和获胜候选耗时。模拟控制器只允许做一次前置探测，
// 其余 15 个候选永远不答；出口快判故意耗完整个 1s 窗口。
func TestNativeCachedHandoffSharesReadinessAndReservesVerify(t *testing.T) {
	var fronts, relays atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var delay time.Duration
		switch {
		case r.Method == http.MethodPut:
			w.WriteHeader(http.StatusNoContent)
			return
		case r.URL.Path == "/proxies/warp-base/delay":
			fronts.Add(1)
			delay = 1500 * time.Millisecond
		default:
			relays.Add(1)
			if r.URL.Path != "/proxies/openvpn-exit~12/delay" {
				// 0.2.239：并发限 5 路（滑动窗口）。非获胜候选快速失败让出名额，
				// 否则 16 个候选里排在后面的获胜候选轮不到被尝试。
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"message":"proxy not found"}`)
				return
			}
			delay = 5429 * time.Millisecond
		}
		select {
		case <-r.Context().Done():
		case <-time.After(delay):
			fmt.Fprint(w, `{"delay":155}`)
		}
	}))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	b := &warpBackend{egressTraceFn: func(int, time.Duration) (subout.TraceInfo, error) {
		time.Sleep(1100 * time.Millisecond)
		return subout.TraceInfo{}, context.DeadlineExceeded
	}}
	cands := &nativeEgressCandidates{}
	for i := 1; i <= 16; i++ {
		cands.NodeIDs = append(cands.NodeIDs, fmt.Sprintf("kr-192.0.2.%d-443", i))
	}
	start := time.Now()
	round, done := nativeRoundContext(context.Background())
	defer done()
	time.Sleep(1113 * time.Millisecond) // 端点缓存命中的握手及验证
	ctx, cancel := nativeKernelContext(round, true)
	defer cancel()
	report := func(string) {}
	if err := probeWarpBaseDataPlane(ctx, port, nil, func(context.Context) int {
		return b.waitWarpBaseReady(ctx, port, report)
	}, report); err != nil {
		t.Fatal(err)
	}
	if err := b.verifyNativeOpenVPNEgress(ctx, port, port, cands, nil, nil, report); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second || b.activeExit() != "openvpn-exit~12" || fronts.Load() != 1 || relays.Load() < 13 {
		t.Fatalf("缓存成功轮=%s，出口=%s，前置请求=%d，候选=%d", elapsed, b.activeExit(), fronts.Load(), relays.Load())
	}
}

func TestCandidateBudgetPreservesQuickCheck(t *testing.T) {
	round, done := nativeRoundContext(context.Background())
	defer done()
	if got := nativeCandidateBudget(round); got != 13*time.Second {
		t.Fatalf("正常预算: %v", got)
	}
	short, cancel := context.WithTimeout(round, 6*time.Second)
	defer cancel()
	// 0.2.240：出口校验异步，不再预留 1s 快判窗；只剩 100ms 切换余量。
	if got := nativeCandidateBudget(short); got > 5950*time.Millisecond || got < 5700*time.Millisecond {
		t.Fatalf("未预留切换和快判窗口: %v", got)
	}
	if nativeExitReserve < 6*time.Second {
		t.Fatal("前置不能占用出口预热与校验时间")
	}
}

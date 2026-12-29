package engine

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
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
	if d := deadline.Sub(start); d < 14*time.Second || d > 14750*time.Millisecond {
		t.Fatalf("未给 15s 整轮保留收尾时间: %v", d)
	}
	// 模拟账号已用去部分预算；再次进入连接函数不能刷新截止时间。
	inner, stop := nativeRoundContext(ctx)
	defer stop()
	if d, _ := inner.Deadline(); !d.Equal(deadline) {
		t.Fatal("子阶段重置了整轮预算")
	}
}

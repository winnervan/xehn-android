package warp

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// 测速口径与 speedtest.net 对齐：**多条并发 TCP 流 + 丢掉慢启动再取稳态**。
//
// 为什么必须这样（2026-11-09 用户实测）：单流、2 秒窗口测出来日本家宽节点只有
// 70–80 KB/s，而同一节点用 speedtest 实测下行 17 Mbps（≈2 MB/s），差了 25 倍。
// 单流在「手机 → WARP → 跨境节点」这条 200–400ms RTT 的链路上会被三件事拖死：
//
//	① TCP 慢启动要几十个 RTT 才爬到线速，2 秒窗口基本全在爬坡段；
//	② 一个包丢了 cwnd 就腰斩，跨境链路这种丢包很常见；
//	③ 单流的窗口上限 = min(本端缓窗, 对端缓窗) / RTT，物理上封顶。
//
// speedtest 用的是 4–8 条并发流，所以它给出的数字才是「这条线路能给多少」。
// 这里照同一口径来：默认 4 流、预热 800ms、窗口 2s；窗口内每 250ms 采一次
// 累计字节，丢掉前两个区间后取**中位数**（见函数内注释：不能直接用总字节 ÷ 时长，
// 否则本端接收缓冲里预热阶段攒下的几 MB 会被算进窗口，读数虚高一个数量级）。
const (
	speedProbeStreams   = 4
	speedProbeWarmup    = 800 * time.Millisecond
	speedProbeWindow    = 2 * time.Second
	speedProbeConnectTO = 5 * time.Second
	// speedProbeBytes 是每条流申请的下载量：64 MiB 保证窗口内不会读完好
	// （读完会触发 EOF，样本就不完整了），又不会真的把流量跑超。
	speedProbeBytes = 64 << 20
)

// SelfcheckProbeWindows 是 [selfcheck] 判据两侧共用的测量窗口（预热、采样）。
//
// 判据要拿「系统隧道」和「出口节点」两个数相比，窗口不同就是在比两种口径的量
// （0.2.222，真机 0.2.221：出口 634KB/s 用 800ms+2s 量、隧道 172KB/s 用
// 600ms+1.2s 量，被判成 forward_slow）。现在 diag_system.go 的
// systemTunnelBpsVia 和 socks_speed.go 的 MeasureViaLocalSocks 都读这个函数，
// 常量只有一处，改了两侧一起变；engine 侧的
// TestSelfcheckProbeWindowsAligned 把这对数字钉住。
func SelfcheckProbeWindows() (warmup, window time.Duration) {
	return speedProbeWarmup, speedProbeWindow
}

// MeasureViaDialer 用调用方提供的拨号器做一次与 selfcheck 同口径的多流测速。
//
// 给「已经预热的原生 OpenVPN 备选出口」用：内核已经为每条候选建好了隧道，
// 只需按代理名拨到测速目标，不能重新握手（会踢掉在用会话）。
func MeasureViaDialer(
	ctx context.Context,
	open func(context.Context) (net.Conn, error),
	streams int,
	warmup, window, budget time.Duration,
) (int64, string) {
	if open == nil {
		return 0, "没有拨号函数"
	}
	if streams <= 0 {
		streams = speedProbeStreams
	}
	if warmup <= 0 {
		warmup = speedProbeWarmup
	}
	if window <= 0 {
		window = speedProbeWindow
	}
	if budget <= 0 {
		budget = 12 * time.Second
	}
	dctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return speedProbePathViaTO(
		dctx, open, probeSpeedHost,
		fmt.Sprintf("/__down?bytes=%d", speedProbeBytes),
		streams, warmup, window, speedProbeConnectTO,
	)
}

// SpeedProbeConnectTimeout 是单条测速流「建连 + TLS 握手」的上限（0.2.224）。
//
// 调用方的总预算（例如排名测速的 nativeRelayRankBudget）必须覆盖它加预热与
// 采样窗，否则候选会以「测速被取消」收场 —— 那是在测调用方的预算，不是测中继。
func SpeedProbeConnectTimeout() time.Duration {
	return speedProbeConnectTO
}

// probeAbortedWhy 区分「整次测量的预算用尽」和「外层取消」（0.2.224）。
//
// 两者都以「测速被取消」开头（selfcheckRetryWorth / relayRankSelfCancelled 依赖
// 这个字样），但排查时含义不同：预算用尽要调预算，外层取消要查谁点了断开/切了会话。
func probeAbortedWhy(ctx context.Context) string {
	switch ctx.Err() {
	case context.Canceled:
		return "测速被取消（外层取消）"
	case context.DeadlineExceeded:
		return "测速被取消（预算耗尽）"
	default:
		return "测速被取消"
	}
}

// speedProbeDialer 打开一条到测速端点的**裸 TCP 连接**；TLS 由本文件负责，
// 这样各条路径（gVisor netstack / Psiphon 隧道 / SOCKS）只要会拨 TCP 就能复用。
type speedProbeDialer func(ctx context.Context) (net.Conn, error)

// speedProbeVia 用多流并发量一次稳态吞吐，返回字节/秒（0 = 没测出来，附原因）。
//
// open 负责拨到 host:443 的裸 TCP；tlsHost 是 TLS SNI（空串表示明文，只用于排错）。
// ctx 是整次测量的预算（覆盖「建连 + 预热 + 采样」）。
func speedProbeVia(
	ctx context.Context,
	open speedProbeDialer,
	tlsHost string,
	streams int,
	warmup, window time.Duration,
) (int64, string) {
	return speedProbeViaTO(ctx, open, tlsHost, streams, warmup, window, speedProbeConnectTO)
}

// speedProbeViaTO 是 speedProbeVia 的可调超时版本。
//
// connectTO 覆盖「拨号 + TLS 握手」，是**最容易误杀慢节点**的地方：4 条流各自
// 都要在 5 秒内完成建连，慢节点（尤其 TCP-over-userspace 的出口）经常
// 只有 1–2 条流来得及，剩下三条直接 `context deadline exceeded`。
// 需要区分「节点不能用」和「节点慢」时要显式调大它、并把流数降到 1。
func speedProbeViaTO(
	ctx context.Context,
	open speedProbeDialer,
	tlsHost string,
	streams int,
	warmup, window time.Duration,
	connectTO time.Duration,
) (int64, string) {
	reqPath := fmt.Sprintf("/__down?bytes=%d", speedProbeBytes)
	return speedProbePathViaTO(ctx, open, tlsHost, reqPath, streams, warmup, window, connectTO)
}

func speedProbePathViaTO(
	ctx context.Context,
	open speedProbeDialer,
	tlsHost, reqPath string,
	streams int,
	warmup, window time.Duration,
	connectTO time.Duration,
) (int64, string) {
	if open == nil {
		return 0, "没有拨号函数"
	}
	if streams <= 0 {
		streams = speedProbeStreams
	}
	if warmup <= 0 {
		warmup = speedProbeWarmup
	}
	if window <= 0 {
		window = speedProbeWindow
	}
	if connectTO <= 0 {
		connectTO = speedProbeConnectTO
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		total atomic.Int64
		live  atomic.Int32
		done  atomic.Int32
		mu    sync.Mutex
		conns []net.Conn
		errs  []string
		wg    sync.WaitGroup
	)
	addConn := func(c net.Conn) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
	}
	addErr := func(stage string, err error) {
		mu.Lock()
		if len(errs) < streams {
			errs = append(errs, stage+": "+shortErr(err))
		}
		mu.Unlock()
	}
	firstErr := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(errs) == 0 {
			return ""
		}
		return errs[0]
	}
	stop := func() {
		mu.Lock()
		cs := conns
		conns = nil
		mu.Unlock()
		for _, c := range cs {
			_ = c.Close()
		}
	}

	reqLine := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: xehn-speed/1\r\n"+
			"Accept: */*\r\nCache-Control: no-store\r\nConnection: close\r\n\r\n",
		reqPath, tlsHost)

	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer done.Add(1)

			dctx, dcancel := context.WithTimeout(runCtx, connectTO)
			conn, err := open(dctx)
			if err != nil {
				dcancel()
				addErr("连接", err)
				return
			}
			addConn(conn)

			var rw net.Conn = conn
			if tlsHost != "" {
				tc := tls.Client(conn, &tls.Config{
					ServerName: tlsHost,
					NextProtos: []string{"http/1.1"},
				})
				if err := tc.HandshakeContext(dctx); err != nil {
					dcancel()
					addErr("TLS", err)
					return
				}
				rw = tc
			}
			// 建连/TLS 的 ctx 到这里就没用了。**不能** defer 到 goroutine 结束：
			// 部分 dialer 会把 ctx 取消当成「这条连接作废」，取消完就读不到数据。
			// 之后的读取只由 runCtx 与「测完统一 Close」控制。
			dcancel()
			if _, err := io.WriteString(rw, reqLine); err != nil {
				addErr("请求", err)
				return
			}
			br := bufio.NewReaderSize(rw, 32<<10)
			resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
			if err != nil {
				addErr("响应", err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				addErr("状态", fmt.Errorf("HTTP %d", resp.StatusCode))
				return
			}
			live.Add(1)
			buf := make([]byte, 32<<10)
			for {
				n, rerr := resp.Body.Read(buf)
				if n > 0 {
					total.Add(int64(n))
				}
				if rerr != nil {
					return
				}
				if runCtx.Err() != nil {
					return
				}
			}
		}()
	}

	// 等第一条流开始出数据。全部流都在建连阶段失败时立刻返回，不要白等。
	readyBy := time.Now().Add(connectTO + 2*time.Second)
	allDone := int32(0)
	for total.Load() == 0 {
		if ctx.Err() != nil {
			stop()
			wg.Wait()
			return 0, probeAbortedWhy(ctx)
		}
		if done.Load() == int32(streams) && total.Load() == 0 {
			allDone = 1
			break
		}
		if time.Now().After(readyBy) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	if total.Load() == 0 {
		stop()
		wg.Wait()
		if e := firstErr(); e != "" {
			return 0, "没有收到数据（" + e + "）"
		}
		if allDone == 1 {
			return 0, "所有测速流都没拿到数据"
		}
		return 0, "首字节超时（等待 " + connectTO.String() + "+2s）"
	}

	// 预热：丢掉慢启动段（时间维度比字节维度稳，慢的流也能被覆盖）。
	if !sleepCtx(ctx, warmup) {
		stop()
		wg.Wait()
		return 0, probeAbortedWhy(ctx)
	}
	// 记下预热结束时的累计字节，供「停住」时说明白到底收了多少（0.2.205）。
	warmupBytes := total.Load()
	// 采样：每 250ms 取一次累计字节，算出**每个区间的瞬时速率**，最后取中位数。
	//
	// 为什么不再用「窗口总字节 ÷ 窗口时长」（0.2.30 的做法）：预热结束时，每条流在
	// 本端（gVisor / 内核）的接收缓冲里已经攒了几 MB（测速栈缓冲上限 4 MiB，4 条流
	// 就是十几 MB）。这些字节其实是**窗口开始前**就收到的，却会在窗口前半段被飞快
	// 读出来并计入窗口 —— 一条 2 MB/s 的链路能报出 17 MB/s（真机日志里一批 kr/jp
	// 节点都是这个量级，用户直接质疑「十几兆正常不」）。
	//
	// 逐区间采样后，前两个区间（排空缓冲）被丢掉，中位数只反映稳态速率；中位数对
	// 「某条流提前读完」这类掉速也免疫。
	const tick = 250 * time.Millisecond
	prev, prevAt := total.Load(), time.Now()
	rates := make([]float64, 0, 16)
	deadline := time.Now().Add(window)
	for {
		wait := tick
		if left := time.Until(deadline); left < wait {
			wait = left
		}
		if !sleepCtx(ctx, wait) {
			stop()
			wg.Wait()
			return 0, probeAbortedWhy(ctx)
		}
		now := time.Now()
		cur := total.Load()
		// 只收长度正常的区间：窗口末尾那个「补零」的区间只有几微秒，除出来的
		// 速率会是几十 GB/s 的野值（中位数能挡住，但没必要留）。
		if dt := now.Sub(prevAt).Seconds(); dt >= 0.15 {
			rates = append(rates, float64(cur-prev)/dt)
		}
		prev, prevAt = cur, now
		if !now.Before(deadline) {
			break
		}
	}

	stop()
	wg.Wait()

	if len(rates) < 2 {
		return 0, "样本太短"
	}
	// 丢掉前两个区间（≈0.5s）：缓冲排空 + 慢启动尾巴。
	if len(rates) > 4 {
		rates = rates[2:]
	}
	med := medianRate(rates)
	if med <= 0 {
		// **带证据的失败**（0.2.205）：这个理由原本只有一句话，而它其实分两种
		// 完全不同的情况，靠日志分辨不出来：
		//
		//	流全都没了（live=0）    → 对端把连接关了/文件读完了，是**探测目标**
		//	                          的问题；真机表现为「隧道明明在转发」却报 n/a。
		//	流还都活着（live=streams）→ 连接开着但一个字节都不来，是**这条路停住**。
		//
		// 真机 0.2.204 两轮都报这个理由，而同一时刻经 mixed-port 量到的出口速度是
		// 112 KB/s 与 2616 KB/s —— 后者显然不该判成「隧道不转发」，所以必须能分辨。
		// 「还有流在等着数据」= 这条路停住，跟探测目标无关；调用方（selfcheck）
		// 据此决定值不值得等一拍重测。
		//
		// 判据用 `done` 而不是 `live`：`live` 只增不减（它在拿到 200 时就 +1，
		// 之后流读完也不减），拿它当「活着」会数错。`done` 是流真正结束时 +1，
		// 所以 `done < streams` 才是「至少还有一条在跑」。
		if alive := int32(streams) - done.Load(); alive > 0 {
			return 0, fmt.Sprintf(
				"通路停住：预热后没有新数据（预热 %s 收 %d KB；%d/%d 条流还在等着数据，采样窗 0 字节）",
				warmup, warmupBytes/1024, alive, streams)
		}
		return 0, fmt.Sprintf(
			"预热后没有新数据（预热 %s 收 %d KB，采样窗 0 字节；流 %d 条：活着 %d，已结束 %d）",
			warmup, warmupBytes/1024, streams, live.Load(), done.Load())
	}
	return int64(med), ""
}

// medianRate 取中位数：对偶发的掉速/抖动免疫，比平均值更接近「稳态能跑多少」。
func medianRate(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	cp := make([]float64, len(v))
	copy(cp, v)
	sort.Float64s(cp)
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

// sleepCtx 睡满 d，ctx 提前结束就返回 false。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

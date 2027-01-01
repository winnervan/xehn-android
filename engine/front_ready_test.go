package engine

// 「交接探测之前先等前置在核心里就绪」（0.2.178）。
//
// 真机 0.2.177 的四次尝试，每一次都是同一个形状（最后三次全都失败）：
//
//	WARP 前置移交内核 wireguard 出站（8.6.112.39:2408）
//	[mihomo] [WG](warp-base) Interface state … now Up      ← 内核刚起来
//	前置交接后数据面未通（第 1/3 次）：Timeout              ← 2.5 秒就问它能不能转发
//	[front] 前置心跳 1 失败：Timeout
//	前置 8.6.112.39:2408 本轮不成立（第 1/2 次）：换端点重来
//
// 问的是一个「刚起来几十毫秒的内核」，不是「这条链路好不好」。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestFrontProbeWaitsForReadyFirst 守「就绪等待发生在探测之前」。
//
// 这里拿一个必然连不上的端口当 apiPort：探不到就一定会走「控制器探测前置失败」
// 那条分支返回。要证明的只有一件事 —— **返回之前，waitReady 已经被调用过**。
// 顺序反了（先探再等）虽然这里也能通过，所以再加一条：waitReady 只许调一次。
func TestFrontProbeWaitsForReadyFirst(t *testing.T) {
	var lines []string
	waited := 0
	err := probeWarpBaseDataPlane(context.Background(), 1, nil, func(context.Context) int {
		waited++
		lines = append(lines, "READY-WAIT")
		return 0
	}, func(s string) { lines = append(lines, s) })

	if waited != 1 {
		t.Fatalf("waitReady 调用 %d 次，应恰好 1 次", waited)
	}
	if err == nil {
		t.Fatal("探不到控制器时必须报错，不能当成数据面已通")
	}
	if !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("错误必须能被 errors.Is 认成 errWarpBaseNoDataPlane，实际: %v", err)
	}
	if len(lines) == 0 || lines[0] != "READY-WAIT" {
		t.Fatalf("第一件事必须是就绪等待，实际顺序: %v", lines)
	}
}

// TestFrontProbeReadyWaitIsOptional 守 nil 安全。
//
// 订阅模式那条路径没有 waitWarpBaseReady 可用（内核是另一套起法），
// 传 nil 不能 panic，也不能改变「探不到就报错」的结论。
func TestFrontProbeReadyWaitIsOptional(t *testing.T) {
	err := probeWarpBaseDataPlane(context.Background(), 1, nil, nil, func(string) {})
	if err == nil || !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("nil waitReady 时仍要报 errWarpBaseNoDataPlane，实际: %v", err)
	}
}

// TestFrontProbeReadyWaitKeepsVerdictWording 守「就绪等待不改变判据的措辞与包装」。
//
// 0.2.163 的早判、0.2.177 的三态，都靠这几句人话在真机日志里被认出来。
// 这一版只动了探测前面的顺序，不许顺手把措辞或 errors.Is 的链路改了。
func TestFrontProbeReadyWaitKeepsVerdictWording(t *testing.T) {
	err := probeWarpBaseDataPlane(context.Background(), 1, nil, func(context.Context) int { return 0 }, func(string) {})
	if err == nil {
		t.Fatal("探不到控制器时必须报错")
	}
	if !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("包装层丢了 errWarpBaseNoDataPlane（上层靠它决定换端点还是换节点）: %v", err)
	}
	if !strings.Contains(err.Error(), "控制器探测前置失败") {
		t.Fatalf("错误措辞变了，现场会认不出来: %s", err.Error())
	}
}

// TestFrontProbeRawFlapsBlocksReady 守「rawFlaps 超标不再宣称数据面已通」（0.2.2xx）。
//
// 交接探测拿到 ms>0 只证明**这一次**探测通了；若内核已经自报重握手 3 次
// （frontFlapsDead），这条会话早断了（自愈要 ~30s），不能拿它当「已通」往下
// 预热 32 秒。走 httptest 假控制器让 ProbeProxyDelay 返回 delay>0，
// fw 喂 3 条 Handshake did not complete 日志（rawFlaps 不回退）。
func TestFrontProbeRawFlapsBlocksReady(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"delay": 120}`))
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	_, portStr, _ := strings.Cut(addr, ":")
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("解析 httptest 端口失败: %v", err)
	}

	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })
	for i := 0; i < frontFlapsDead; i++ {
		w.observe("[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying")
	}
	if got := w.rawFlapsNow(); got != frontFlapsDead {
		t.Fatalf("测试夹具：rawFlaps 应为 %d，实际 %d", frontFlapsDead, got)
	}

	err = probeWarpBaseDataPlane(context.Background(), port, w, nil, func(s string) { lines = append(lines, s) })
	if err == nil {
		t.Fatal("rawFlaps>=frontFlapsDead 时不得宣称数据面已通")
	}
	if !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("必须仍能被 errors.Is 认成 errWarpBaseNoDataPlane（上层靠它换端点）: %v", err)
	}
	if !strings.Contains(err.Error(), "累计重握手") {
		t.Fatalf("错误措辞要说明累计重握手超标: %s", err.Error())
	}
	for _, s := range lines {
		if strings.Contains(s, "数据面已通") {
			t.Fatalf("拦住时不能先说「已通」: %s", s)
		}
	}

	// 对照：同一个假控制器、fw 为 nil（旧调用面）或 rawFlaps 未到阈值时，
	// 探测成功仍应返回 nil 并打出「已通」。
	if err := probeWarpBaseDataPlane(context.Background(), port, nil, nil, func(string) {}); err != nil {
		t.Fatalf("fw==nil 时原行为应保持不变，实际: %v", err)
	}
	w2 := newFrontWatch(func(string) {})
	w2.observe("[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying")
	w2.observe("[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying")
	var okLines []string
	if err := probeWarpBaseDataPlane(context.Background(), port, w2, nil, func(s string) { okLines = append(okLines, s) }); err != nil {
		t.Fatalf("rawFlaps 未到阈值时探测成功应返回 nil，实际: %v", err)
	}
	if !strings.Contains(strings.Join(okLines, "\n"), "数据面已通") {
		t.Fatalf("rawFlaps 未到阈值时应正常报告已通，实际日志: %v", okLines)
	}
}

// 0.2.241（审计 P0）：第 1 次交接探测超时后，心跳探测成功就是「前置此刻能过字节」
// 的确凿证据 —— 必须直接放行，不再烧完剩余两次探测（原来会白等 5s）。
func TestFrontProbeHeartbeatOKReleasesImmediately(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusGatewayTimeout)
			fmt.Fprint(w, `{"message":"Timeout"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"delay":167}`)
	}))
	defer srv.Close()
	_, portStr, _ := strings.Cut(srv.Listener.Addr().String(), ":")
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("解析 httptest 端口失败: %v", err)
	}

	var lines []string
	fw := newFrontWatch(func(s string) { lines = append(lines, s) })
	start := time.Now()
	err = probeWarpBaseDataPlane(context.Background(), port, fw, nil,
		func(s string) { lines = append(lines, s) })
	if err != nil {
		t.Fatalf("心跳探测成功就必须放行，实际报错：%v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("心跳成功后仍等了 %s（应直接放行）", elapsed)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "直接放行") || !strings.Contains(joined, "前置心跳探测成功") {
		t.Fatalf("日志缺少「心跳成功直接放行」：\n%s", joined)
	}
	if calls != 2 {
		t.Fatalf("放行后不应再探测：共请求 %d 次（应为 2：1 次交接 + 1 次心跳）", calls)
	}
}

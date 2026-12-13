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
	"strings"
	"testing"
)

// TestFrontProbeWaitsForReadyFirst 守「就绪等待发生在探测之前」。
//
// 这里拿一个必然连不上的端口当 apiPort：探不到就一定会走「控制器探测前置失败」
// 那条分支返回。要证明的只有一件事 —— **返回之前，waitReady 已经被调用过**。
// 顺序反了（先探再等）虽然这里也能通过，所以再加一条：waitReady 只许调一次。
func TestFrontProbeWaitsForReadyFirst(t *testing.T) {
	var lines []string
	waited := 0
	err := probeWarpBaseDataPlane(1, nil, func() {
		waited++
		lines = append(lines, "READY-WAIT")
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
	err := probeWarpBaseDataPlane(1, nil, nil, func(string) {})
	if err == nil || !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("nil waitReady 时仍要报 errWarpBaseNoDataPlane，实际: %v", err)
	}
}

// TestFrontProbeReadyWaitKeepsVerdictWording 守「就绪等待不改变判据的措辞与包装」。
//
// 0.2.163 的早判、0.2.177 的三态，都靠这几句人话在真机日志里被认出来。
// 这一版只动了探测前面的顺序，不许顺手把措辞或 errors.Is 的链路改了。
func TestFrontProbeReadyWaitKeepsVerdictWording(t *testing.T) {
	err := probeWarpBaseDataPlane(1, nil, func() {}, func(string) {})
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

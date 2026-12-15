package engine

import (
	"errors"
	"strings"
	"testing"
)

// TestOpenvpnExitWarmupFailure 钉住「哪些失败值得降级成纯 WARP」。
//
// 依据是真机 0.2.205（2026-12-15 21:0x）：7 次连接尝试 4 次失败，其中几次
// 前置心跳 4/4 通、系统 tun 也已建好，只是三台家宽中继都没在窗口内开始转发 ——
// 那种情况下降级能给用户一条能用的 WARP，而不是什么都没有。
//
// 反过来，账号坏 / 端点全不通 / tun 已失效 / 用户取消 这几种降级也救不回来，
// 必须**不**触发降级（否则只是把失败拖长一轮）。
func TestOpenvpnExitWarmupFailure(t *testing.T) {
	// 真机原文，必须降级。
	for _, msg := range []string{
		"试了 3 个 OpenVPN 中继都没能开始转发（最后一个错误：出口在 8s 内没能开始转发: Timeout → http://1.1.1.1/）",
		"试了 3 个 OpenVPN 中继都没能开始转发（最后一个错误：出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）",
		"前置交接后数据面不通：前置抖动导致中继预热窗不够（试了 3 个 OpenVPN 中继都没能开始转发…）",
		"OpenVPN 出口：中继 jp-1.2.3.4-1195 没能起来（出口在 20s 内没能开始转发: Timeout）",
	} {
		if !openvpnExitWarmupFailure(errors.New(msg)) {
			t.Fatalf("该降级的没降级：%q", msg)
		}
	}
	// 降级救不回来的，必须不降级。
	for _, msg := range []string{
		"系统 tun 已失效（bad file descriptor）：连接多半已被取消，请重新连接",
		"context canceled",
		"配置解析失败: yaml: line 3: mapping values are not allowed",
		"分配本地端口失败",
		"OpenVPN 出口已开启，但没有可用的节点配置（到设置 → OpenVPN 出口 → 刷新节点列表）",
		"Psiphon 与 OpenVPN 都是最终出口，只能选一个",
	} {
		if openvpnExitWarmupFailure(errors.New(msg)) {
			t.Fatalf("不该降级的却降级了：%q", msg)
		}
	}
	if openvpnExitWarmupFailure(nil) {
		t.Fatal("nil 错误不该触发降级")
	}
}

// TestNoInProcessExitFallback 钉住 0.2.209 的决定：**不**在同一进程里重拨纯 WARP。
//
// 两份真机日志、六次触发，六次都是同一个错：
//
//	降级到纯 WARP 也没成功（没有可用端点：116 次尝试都没握手成功）
//
// 116 = 29 端点 × 4 端口，每次约 85ms（发送/配置阶段就失败，不是等超时），
// 而当时前置心跳 2/2、4/4 通。0.2.208 已经排除过预扫描与退场时序：
// `本轮从最快的 …` 行消失、预算确实压到了 20s，结果一模一样。
//
// 结论：在这个已经跑过一次出口的进程里，`warp.Dial` 的 fd 路径立不起来。
// 这条路必须删掉 —— 它白烧约十秒，还把真正的错因埋在一句更响的错误后面。
// 取而代之的是**给用户一条能走的路**（关掉出口重连＝App 建新 tun 的全新会话）。
func TestNoInProcessExitFallback(t *testing.T) {
	src, err := readFileForTest("warpbackend.go")
	if err != nil {
		t.Fatalf("读 warpbackend.go 失败: %v", err)
	}
	// 不许再出现「出口失败后再 dial 一次纯 WARP」的写法。
	if strings.Contains(src, "plainWARPFallbackBudget") ||
		strings.Contains(src, "pres.ExitFallback = \"warp\"") {
		t.Fatal("进程内自动降级又回来了：两份日志六次全败，只会白烧十秒")
	}
	// 但必须保留可操作的出路。
	if !strings.Contains(src, "到 设置 → 出口 选「无」再连一次") {
		t.Fatal("出口起不来时没有告诉用户怎么办：这句是替代自动降级的唯一出路")
	}
}

package engine

import (
	"errors"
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

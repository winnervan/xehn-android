package engine

import (
	"errors"
	"strings"
	"testing"
	"time"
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

// TestOpenvpnWarmupWorthMarking 钉住 0.2.210：短窗超时不许写进失败记忆。
//
// 真机 2026-12-16 07:1x：14 次连接仅 3 次成功，失败里 35 次卡在 8s（短窗）、
// 17 次卡在 20s、3 次 12s。那 35 次几乎都是同一个自我实现的循环 ——
//
//	满窗失败一次 → 写进失败记忆 → 下次只给短窗 → 短窗内超时 → 又写一次记忆
//
// 而同一份日志里成功轮的中继是 8–10s 才预热完的（第 3 个候选正好在「已等待 10s」
// 那一刻通过），短窗超时几乎什么都没证明。
func TestOpenvpnWarmupWorthMarking(t *testing.T) {
	cases := []struct {
		name   string
		window time.Duration
		want   bool
	}{
		{"短窗（失败记忆给的）", nativeOpenVPNWarmupWindowDead, false},
		{"单候选窗", nativeOpenVPNWarmupWindowSolo, true},
		{"满窗", nativeOpenVPNWarmupWindow, true},
		{"零值（异常路径）", 0, false},
	}
	for _, c := range cases {
		if got := openvpnWarmupWorthMarking(c.window); got != c.want {
			t.Fatalf("%s（%s）：期望 %v，得到 %v", c.name, c.window, c.want, got)
		}
	}
	// 短窗必须明显短于满窗，否则「快速确认已知坏节点」这个存在理由就没了；
	// 但也不能短到连正常预热（真机 8–10s）都装不下。
	if nativeOpenVPNWarmupWindowDead >= nativeOpenVPNWarmupWindow {
		t.Fatalf("短窗 %s 不小于满窗 %s：失败轮压不下去",
			nativeOpenVPNWarmupWindowDead, nativeOpenVPNWarmupWindow)
	}
	if nativeOpenVPNWarmupWindowDead < 10*time.Second {
		t.Fatalf("短窗 %s 小于 10s：真机成功轮的中继要 8–10s 才预热完，短窗会把它判死",
			nativeOpenVPNWarmupWindowDead)
	}
}

// TestSoloCandidateGetsFullWarmupWindow 钉住 0.2.211：只有 1 个候选时也要给满窗。
//
// 0.2.183 把单候选压到 12s，理由是「只有一个候选时不存在先到，等满 20s 只是拖长
// 失败轮」。那只在「反正要失败」时成立，却漏了另一半：**单候选一超时整轮就废**，
// 没有第二个候选能接。而 0.2.160 定 20s 的依据正是「成功轮最慢 15.7s 才预热通过」
// —— 12s 比这个观测值还短，结构上就会丢掉本该成功的节点。
//
// 真机 2026-12-16 08:0x（0.2.210）：
//
//	WARP 模式：OpenVPN 出口候选 1 个（首选 kr-183.101.245.95-44110 + 0 个备选中继）
//	中继 kr-183.101.245.95-44110 未能起来（出口在 12s 内没能开始转发: Timeout）
//	连接失败: 试了 1 个 OpenVPN 中继都没能开始转发
//
// 该轮前置上游 5525 KB/s、心跳正常，纯粹是窗口不够。
func TestSoloCandidateGetsFullWarmupWindow(t *testing.T) {
	if got := nativeWarmupWindowFor(1); got != nativeOpenVPNWarmupWindow {
		t.Fatalf("单候选拿到 %s，期望满窗 %s：唯一候选超时等于整轮失败，没有备选可退",
			got, nativeOpenVPNWarmupWindow)
	}
	if got := nativeWarmupWindowFor(3); got != nativeOpenVPNWarmupWindow {
		t.Fatalf("3 候选拿到 %s，期望 %s", got, nativeOpenVPNWarmupWindow)
	}
	// 0.2.160 的观测值：成功轮最慢 15.7s。窗口必须比它长，否则结构上会丢节点。
	if nativeOpenVPNWarmupWindow <= 15*time.Second+700*time.Millisecond {
		t.Fatalf("满窗 %s 没覆盖「最慢 15.7s」这条实测：短于它的窗口会丢掉本该成功的节点",
			nativeOpenVPNWarmupWindow)
	}
}

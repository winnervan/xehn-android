package warp

import (
	"testing"
	"time"
)

// TestEndpointHandshakeBudget 钉住「单端点试检预算要按剩余时间摊开」（0.2.187）。
//
// 真机 0.2.186 原文（60 秒、零收获）：
//
//	[tunnel] [warp] 候选端点 29 个 × 端口 [2408 500 1701 4500]（awg），预算 1m0s
//	[engine] 连接失败: WARP 前置隧道建立失败: 在 1m0s 内没有找到可用端点（试了 3 次）
//
// 29 个候选只试了 3 个：单端点吃满 20s 的用户设置，60s 正好装 3 个。而同一份
// 日志里**成功的**端点都是秒级握手，5 秒的窗口对它们完全够用。
func TestEndpointHandshakeBudget(t *testing.T) {
	const hs = 20 * time.Second

	// 剩余时间充足（比如刚进循环、预算 60s）：仍按 wantTries 摊开，不会吃满 20s。
	if got := endpointHandshakeBudget(hs, 60*time.Second, 3); got != 20*time.Second {
		t.Errorf("60s/3 = 20s，应等于用户设置上限，实际 %v", got)
	}
	// 剩余 30s、还要试 3 次：每次 10s。
	if got := endpointHandshakeBudget(hs, 30*time.Second, 3); got != 10*time.Second {
		t.Errorf("30s/3 应为 10s，实际 %v", got)
	}
	// 剩余 6s：摊成 2s 太短，夹到 3s 地板。
	if got := endpointHandshakeBudget(hs, 6*time.Second, 3); got != 3*time.Second {
		t.Errorf("6s/3=2s 应夹到 3s 地板，实际 %v", got)
	}
	// 剩余 2s：连地板都放不下，只能给 2s（不能超过剩余时间）。
	if got := endpointHandshakeBudget(hs, 2*time.Second, 3); got != 2*time.Second {
		t.Errorf("剩余 2s 时应给 2s，实际 %v", got)
	}
	// 用户把连接超时设得很小（5s）：不许被放大。
	if got := endpointHandshakeBudget(5*time.Second, 60*time.Second, 3); got != 5*time.Second {
		t.Errorf("用户设置 5s 时不该放大，实际 %v", got)
	}
	// 没设置（0）：按 20s 兜底。
	if got := endpointHandshakeBudget(0, 60*time.Second, 3); got != 20*time.Second {
		t.Errorf("未设置时应按 20s 兜底，实际 %v", got)
	}
	// wantTries 非法：按 1 处理，等于 min(handshake, rest)。
	if got := endpointHandshakeBudget(hs, 8*time.Second, 0); got != 8*time.Second {
		t.Errorf("wantTries=0 应等价于只要 1 次，实际 %v", got)
	}
	// 关键收益：同样 60s 预算，摊短之后能试的次数必须变多。
	tries := 0
	rest := 60 * time.Second
	for rest > 3*time.Second && tries < 40 {
		b := endpointHandshakeBudget(hs, rest, 3)
		rest -= b
		tries++
	}
	if tries < 5 {
		t.Fatalf("60s 预算下只够试 %d 次：这就是「29 个候选试了 3 个」的老毛病", tries)
	}
}

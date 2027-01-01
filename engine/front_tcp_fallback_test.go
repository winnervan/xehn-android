package engine

// 0.2.241（审计 P1）：前置健康时「候选整批没通过」才值得下一轮优先 TCP 中继；
// 前置自己坏（内核自报重握手）时优先 TCP 只会把下一轮也赌死。

import "testing"

func TestFrontHealthyForTCP(t *testing.T) {
	if !frontHealthyForTCP(nil) {
		t.Fatal("没有前置观察器（订阅旧路径）时应视为健康")
	}
	fw := newFrontWatch(func(string) {})
	if !frontHealthyForTCP(fw) {
		t.Fatal("新会话、0 次重握手应视为健康")
	}
	for i := 0; i < frontFlapsDead; i++ {
		fw.observe("[mihomo] [WG](warp-base) peer(x) - Handshake did not complete after 5 seconds, retrying")
	}
	if fw.rawFlapsNow() == 0 {
		t.Fatalf("测试夹具：frontFlapsDead 次重握手后 rawFlaps 不应为 0")
	}
	if frontHealthyForTCP(fw) {
		t.Fatal("前置自报重握手时不得标记「前置健康」→ 下一轮不该优先 TCP")
	}
}

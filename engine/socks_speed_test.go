package engine

import "testing"

// 0.2.192：没有会话时出口测速必须老实返回 0。
//
// 真机上这个调用发生在「刚连上」的路径里（App 侧 `measureExitBps` 的第一步），
// 那时 wb 可能还没装、SocksAddr 还是空的。它要是 panic 或阻塞，连接会被测速拖住；
// 要是返回垃圾正数，selfcheck 会拿一个凭空的 egress 基线去判 forward_slow。
func TestMeasureEgressViaLocalSocksWithoutSession(t *testing.T) {
	e := &Engine{}
	if bps := e.MeasureEgressViaLocalSocks(); bps != 0 {
		t.Fatalf("没有会话时不该量出速度，got %d", bps)
	}
}

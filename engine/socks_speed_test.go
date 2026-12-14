package engine

import "testing"

// 0.2.192/0.2.193：没有会话时出口测速必须老实返回 0，且**不许 panic**。
//
// 真机上这个调用发生在「刚连上」的路径里（App 侧 `measureExitBps` 的第一步），
// 那时 wb 可能还没装、mixed-port 还是 0。它要是 panic 或阻塞，连接会被测速拖住；
// 要是返回垃圾正数，selfcheck 会拿一个凭空的 egress 基线去判 forward_slow。
//
// 零值 Engine 的 `e.sess` 是 nil，而 (*session).logf 会在 nil 上取锁 ——
// 所以这条路必须走 speedLogf 的安全壳。
func TestMeasureEgressViaLocalSocksWithoutSession(t *testing.T) {
	e := &Engine{}
	if bps := e.MeasureEgressViaLocalSocks(); bps != 0 {
		t.Fatalf("没有会话时不该量出速度，got %d", bps)
	}
}

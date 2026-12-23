package engine

import (
	"testing"

	"github.com/xhwarp/android-engine/warp"
)

func TestCloseStopsKernelForNativeWARPOpenVPN(t *testing.T) {
	old := stopSuboutFn
	calls := 0
	stopSuboutFn = func() { calls++ }
	defer func() { stopSuboutFn = old }()

	b := &warpBackend{}
	b.mu.Lock()
	// 原生 WARP+OpenVPN 的特征：subEgressKind=openvpn，但 subPorts 永远为 nil。
	b.session = warp.NewHandoffSession("awg", "8.6.112.1:2408")
	b.subEgressKind = "openvpn"
	b.activeExitName = "openvpn-exit~1"
	b.mu.Unlock()

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("原生 WARP+OpenVPN 模式 Close 应调用一次停内核，实际 %d", calls)
	}
	if b.activeExitName != "" {
		t.Fatalf("Close 后 activeExitName 未清空：%q", b.activeExitName)
	}
}

func TestCloseWithoutSessionDoesNotStopKernel(t *testing.T) {
	old := stopSuboutFn
	calls := 0
	stopSuboutFn = func() { calls++ }
	defer func() { stopSuboutFn = old }()

	b := &warpBackend{}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("没有会话时 Close 不该停别人的内核，实际调用 %d 次", calls)
	}
}

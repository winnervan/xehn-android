package warp

import (
	"net/netip"
	"testing"
	"time"
)

func TestResetLocalSessionStateClearsGlobals(t *testing.T) {
	masqueAcct = &account{PrivateKey: "old-masque"}
	outerAcct = &account{PrivateKey: "old-outer"}
	outer = &nest{}
	masqueNest.Store(&masqueNestState{})
	meta := "1.1.1.1:443"
	metaAddr.Store(&meta)
	ping := netip.MustParseAddr("1.1.1.1")
	pingAddr.Store(&ping)
	lastGoodUnderlay.Store("awg")
	lastFastProtoFail.Store(time.Now())
	probeSpeedIP.Store("162.159.140.220")
	lastMasquePinFail.Store(time.Now())
	ovpnLocalAddr.Store("198.18.0.1")
	scanInterface = "wlan0"
	scanSourceIP = netip.MustParseAddr("192.168.1.2")

	ResetLocalSessionState()

	if masqueAcct != nil || outerAcct != nil || outer != nil {
		t.Fatal("嵌套/账号进程内副本未清空")
	}
	if masqueNest.Load() != nil || metaAddr.Load() != nil || pingAddr.Load() != nil {
		t.Fatal("netstack/meta/ping 指针未清空")
	}
	if v, _ := lastGoodUnderlay.Load().(string); v != "" {
		t.Fatalf("lastGoodUnderlay 未清空：%q", v)
	}
	if v, _ := lastFastProtoFail.Load().(time.Time); !v.IsZero() {
		t.Fatalf("lastFastProtoFail 未清空：%v", v)
	}
	if v, _ := probeSpeedIP.Load().(string); v != "" {
		t.Fatalf("probeSpeedIP 未清空：%q", v)
	}
	if v, _ := lastMasquePinFail.Load().(time.Time); !v.IsZero() {
		t.Fatalf("lastMasquePinFail 未清空：%v", v)
	}
	if v, _ := ovpnLocalAddr.Load().(string); v != "" {
		t.Fatalf("ovpnLocalAddr 未清空：%q", v)
	}
	if scanInterface != "" || scanSourceIP.IsValid() {
		t.Fatalf("扫描接口/源地址未清空：%q %v", scanInterface, scanSourceIP)
	}
}

// TestOVPNLocalAddrResetBoundary 钉住 ovpnLocalAddr 复位后的边界（0.2.227）：
// 复位后必须回落到「未设置」状态（HostStackProbeInTunnel 才会退回 172.16.0.2），
// 不能残留上一轮的 198.18.0.1 让下一轮误跳过。
func TestOVPNLocalAddrResetBoundary(t *testing.T) {
	SetOpenVPNLocalAddr("198.18.0.1")
	if a, ok := openVPNLocalAddrNow(); !ok || a.String() != "198.18.0.1" {
		t.Fatalf("设置后应读到 198.18.0.1，实际 %v %v", a, ok)
	}
	ResetLocalSessionState()
	if a, ok := openVPNLocalAddrNow(); ok {
		t.Fatalf("复位后不该还有 tun 本机地址：%v", a)
	}
	// 非法值同样应被拒绝，避免把坏地址当成本机 tun 地址参与路由比对。
	SetOpenVPNLocalAddr("not-an-ip")
	if a, ok := openVPNLocalAddrNow(); ok {
		t.Fatalf("非法地址不该被接受：%v", a)
	}
	SetOpenVPNLocalAddr("")
}

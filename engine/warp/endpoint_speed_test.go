package warp

import (
	"context"
	"net"
	"runtime"
	"testing"
)

type spyProtector struct {
	fds []int
}

func (s *spyProtector) Protect(fd int) bool {
	s.fds = append(s.fds, fd)
	return true
}

func TestSeedProbeSpeedIPRejectsInvalidAndPrivate(t *testing.T) {
	prev, _ := probeSpeedIP.Load().(string)
	probeSpeedIP.Store("")
	t.Cleanup(func() { probeSpeedIP.Store(prev) })

	for _, bad := range []string{"", "not-an-ip", "127.0.0.1", "10.0.0.1", "192.168.1.1", "0.0.0.0", "2606:4700::1"} {
		if got := seedProbeSpeedIP(bad); got != "" {
			t.Fatalf("seedProbeSpeedIP(%q) = %q, want empty", bad, got)
		}
	}

	if got := resolveProbeSpeedIP(context.Background(), nil); got != probeSpeedFallbackIPv4 {
		t.Fatalf("resolveProbeSpeedIP fallback = %q, want %q", got, probeSpeedFallbackIPv4)
	}

	if got := seedProbeSpeedIP("172.66.0.218"); got != "172.66.0.218" {
		t.Fatalf("seedProbeSpeedIP valid = %q, want 172.66.0.218", got)
	}
	if got := resolveProbeSpeedIP(context.Background(), nil); got != "172.66.0.218" {
		t.Fatalf("resolveProbeSpeedIP cached = %q, want 172.66.0.218", got)
	}
}

func TestLookupProbeSpeedIPRespectsActiveTunFD(t *testing.T) {
	prev, _ := probeSpeedIP.Load().(string)
	prevFD := tunFD
	probeSpeedIP.Store("")
	tunFD = 186
	t.Cleanup(func() {
		probeSpeedIP.Store(prev)
		tunFD = prevFD
	})

	// When tunFD > 0 and no trusted tunnel DNS has seeded probeSpeedIP yet,
	// lookupProbeSpeedIP must immediately return the fallback IP instead of
	// leaking host DNS into an unconnected system VPN fd.
	if got := lookupProbeSpeedIP(); got != probeSpeedFallbackIPv4 {
		t.Fatalf("lookupProbeSpeedIP with tunFD>0 = %q, want %q", got, probeSpeedFallbackIPv4)
	}
}

func TestBuildWARPBaseParamsProtocols(t *testing.T) {
	if _, ok := BuildWARPBaseParams("masque", "162.159.192.1:443", 1280); ok {
		t.Fatal("masque 不支持 mihomo wireguard 出站，不应构造 WARPBaseParams")
	}
	if _, ok := BuildWARPBaseParams("wwarp", "8.6.112.100:2408", 1280); ok {
		t.Fatal("wwarp 不支持直接移交 mihomo 单层 wireguard 出站")
	}
	if _, ok := BuildWARPBaseParams("awg", "", 1280); ok {
		t.Fatal("空端点不应构造 WARPBaseParams")
	}
	wbAWG, ok := BuildWARPBaseParams("awg", "8.6.112.100:2408", 1280)
	if !ok || wbAWG.Jc <= 0 || wbAWG.PrivateKey == "" || wbAWG.PeerPublicKey == "" || wbAWG.Endpoint != "8.6.112.100:2408" {
		t.Fatalf("awg BuildWARPBaseParams failed: ok=%v %+v", ok, wbAWG)
	}
	wbWG, ok := BuildWARPBaseParams("wg", "8.6.112.100:2408", 1360)
	if !ok || wbWG.Jc != 0 || wbWG.MTU != 1360 {
		t.Fatalf("wg BuildWARPBaseParams should keep Jc=0 & MTU=1360: ok=%v %+v", ok, wbWG)
	}
	sess := NewHandoffSession("awg", "8.6.112.100:2408")
	if sess.Endpoint != "8.6.112.100:2408" || sess.UnderlayProto != "awg" || sess.tn != nil {
		t.Fatalf("unexpected handoff session: %+v", sess)
	}
	sess.Close()
}

func TestProtectControlProtectsOutboundAndSkipsLoopback(t *testing.T) {
	if shouldProtectAddress("127.0.0.1:42039") {
		t.Fatal("127.0.0.1 loopback should skip protect")
	}
	if shouldProtectAddress("[::1]:1080") {
		t.Fatal("::1 loopback should skip protect")
	}
	for _, addr := range []string{"", ":0", "0.0.0.0:0", "8.6.112.100:2408", "[2606:4700::1]:2408"} {
		if !shouldProtectAddress(addr) {
			t.Fatalf("address %q must call protectControl", addr)
		}
	}

	prev := currentProtector()
	spy := &spyProtector{}
	SetProtector(spy)
	t.Cleanup(func() { SetProtector(prev) })

	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer pc.Close()
	raw, err := pc.(*net.UDPConn).SyscallConn()
	if err != nil {
		t.Fatalf("syscall conn: %v", err)
	}

	if err := ProtectControl("tcp", "127.0.0.1:42039", raw); err != nil {
		t.Fatalf("loopback ProtectControl err: %v", err)
	}
	if len(spy.fds) != 0 {
		t.Fatalf("loopback address should skip Protect(), got %v", spy.fds)
	}

	if err := ProtectControl("udp", ":0", raw); err != nil {
		t.Fatalf("wildcard listen ProtectControl err: %v", err)
	}
	if err := ProtectControl("udp", "8.6.112.100:2408", raw); err != nil {
		t.Fatalf("outbound ProtectControl err: %v", err)
	}
	if runtime.GOOS == "android" && len(spy.fds) != 2 {
		t.Fatalf("expected 2 Protect calls on Android, got %d", len(spy.fds))
	}
}

// TestSeedProbeSpeedIPRejectsFakeIPPool 是 0.2.166 的**行为合同**。
//
// 0.2.165 真机原文（每一轮都出现）：
//
//	[vpn] 测速流中断：failed to connect to speed.cloudflare.com/198.19.0.5 (port 443)
//	      from /198.18.0.1 after 5000ms
//	[selfcheck] egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
//
// 198.19.0.5 是内核 fake-ip 模式给域名分配的假地址，落在 198.18.0.0/15 里。
// 而 Go 的 net.IP.IsPrivate **不**把这一段算私有（它是 RFC 2544 基准测试段），
// 于是旧校验放它过关、写进缓存，之后每次自检都打在同一个假地址上。
//
// 谁要是把 fake-ip 池这一条删掉，这条用例立刻红 —— 因为那等于让
// 「隧道=n/a」永远无法被真正测出来。
func TestSeedProbeSpeedIPRejectsFakeIPPool(t *testing.T) {
	prev, _ := probeSpeedIP.Load().(string)
	probeSpeedIP.Store("")
	t.Cleanup(func() { probeSpeedIP.Store(prev) })

	for _, bad := range []string{
		"198.19.0.5",     // 真机那一例
		"198.18.0.1",     // 内层 tun 自己的地址
		"198.18.255.254", // 池的末尾
		"198.19.255.255", // 池的末尾
	} {
		if got := seedProbeSpeedIP(bad); got != "" {
			t.Fatalf("seedProbeSpeedIP(%q) = %q，fake-ip 池里的地址不能当测速目标", bad, got)
		}
	}

	// 池外的地址必须照旧放行：真机里能用的解析结果是 162.159.140.x / 172.66.0.x。
	for _, good := range []string{"162.159.140.220", "172.66.0.218", "104.16.132.229"} {
		probeSpeedIP.Store("")
		if got := seedProbeSpeedIP(good); got != good {
			t.Fatalf("seedProbeSpeedIP(%q) = %q，池外地址不该被拒", good, got)
		}
	}
}

// TestCachedProbeSpeedIPSelfHeals 守「缓存里已经是坏值也要能自愈」。
//
// 升级前写进去的假地址不该让人重启 App 才能修好诊断；读到就扔，
// 下一次解析会重新走 resolveProbeSpeedIP 或回落任播地址。
func TestCachedProbeSpeedIPSelfHeals(t *testing.T) {
	prev, _ := probeSpeedIP.Load().(string)
	t.Cleanup(func() { probeSpeedIP.Store(prev) })

	probeSpeedIP.Store("198.19.0.5")
	if got := cachedProbeSpeedIP(); got != "" {
		t.Fatalf("坏缓存应被读成空（并清掉），实际 %q", got)
	}
	if v, _ := probeSpeedIP.Load().(string); v != "" {
		t.Fatalf("坏值应已清空，实际缓存里还是 %q", v)
	}

	probeSpeedIP.Store("162.159.140.220")
	if got := cachedProbeSpeedIP(); got != "162.159.140.220" {
		t.Fatalf("好缓存应原样返回，实际 %q", got)
	}
}

// TestUnusableProbeIPv4 逐条钉住拒绝表：每一条都对应一种真机上必然超时的地址。
func TestUnusableProbeIPv4(t *testing.T) {
	bad := []string{
		"127.0.0.1",       // 回环
		"10.0.0.1",        // 私网
		"192.168.1.1",     // 私网
		"172.16.0.1",      // 私网
		"0.0.0.0",         // 未指定
		"169.254.1.1",     // 链路本地
		"198.19.0.5",      // fake-ip 池
		"240.0.0.1",       // 保留段
		"255.255.255.255", // 广播
	}
	for _, s := range bad {
		if !unusableProbeIPv4(net.ParseIP(s).To4()) {
			t.Errorf("%s 应判为不可用", s)
		}
	}
	for _, s := range []string{"162.159.140.220", "172.66.0.218", "1.1.1.1", "8.8.8.8"} {
		if unusableProbeIPv4(net.ParseIP(s).To4()) {
			t.Errorf("%s 不该判为不可用", s)
		}
	}
	// IPv6 传进来（To4 为 nil）也必须判不可用，不能 panic。
	if !unusableProbeIPv4(net.ParseIP("2606:4700::1").To4()) {
		t.Error("IPv6 经 To4() 得 nil，应判不可用")
	}
}

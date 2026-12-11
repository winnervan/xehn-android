package warp

import "testing"

// TestBuildWARPBaseParamsPrefersFrontAccount 钉住「内核前端用前置专用账号」。
//
// 这条规则是 0.2.158 的全部意义：同一把私钥同时存在两条会话会被 Cloudflare 来回踢，
// 真机表现是 keepalive 有去无回、每 15 秒重握手、出口 32 秒全超时。所以这里必须
// 确认 BuildWARPBaseParams 真的换成了前置账号 —— 以及**地址也一起换**：拿主账号的
// IPv4 配前置专用私钥，端点会直接丢弃我们的包，症状比不换更糟。
func TestBuildWARPBaseParamsPrefersFrontAccount(t *testing.T) {
	// 备份并恢复全局账号状态，避免影响同包其它用例。
	oldPriv, oldPub, oldV4, oldV6 := warpPrivateKey, warpPublicKey, warpAddress, warpAddressV6
	defer func() {
		warpPrivateKey, warpPublicKey, warpAddress, warpAddressV6 = oldPriv, oldPub, oldV4, oldV6
		setFrontAccount(account{})
	}()
	warpPrivateKey, warpPublicKey = "main-priv", "main-pub"
	warpAddress, warpAddressV6 = "172.16.0.2", "2606:4700:110::1"

	setFrontAccount(account{PrivateKey: "front-priv", PeerPublicKey: "front-pub", IPv4: "172.16.0.9"})
	p, ok := BuildWARPBaseParams("awg", "8.6.112.164:2408", 1280)
	if !ok {
		t.Fatal("awg 前置应当可以渲染成内核 wireguard 出站")
	}
	if p.PrivateKey != "front-priv" || p.PeerPublicKey != "front-pub" {
		t.Fatalf("没有用前置专用账号（priv=%q pub=%q）：同一把私钥两条会话会被互踢",
			p.PrivateKey, p.PeerPublicKey)
	}
	if p.Address4 != "172.16.0.9" {
		t.Fatalf("地址没跟着账号走（Address4=%q）：端点会丢弃不属于该设备的源地址", p.Address4)
	}
	// 前置账号没有 IPv6 时沿用主账号的 v6 是可以接受的（v6 只是额外地址，
	// 绝大部分端点走 v4）；这里钉住行为，避免以后顺手改成「一律清空」而丢 v6 能力。
	if p.Address6 != "2606:4700:110::1" {
		t.Fatalf("前置账号缺 IPv6 时应沿用主账号地址，实际 %q", p.Address6)
	}

	// 只有半份（没有对端公钥）不算就绪，必须回落主账号。
	setFrontAccount(account{PrivateKey: "half"})
	p2, _ := BuildWARPBaseParams("awg", "8.6.112.164:2408", 1280)
	if p2.PrivateKey != "main-priv" {
		t.Fatalf("半份前置账号被当成可用（priv=%q）：握手会必然失败", p2.PrivateKey)
	}

	// 清掉前缀账号后同样是主账号。
	setFrontAccount(account{})
	p3, _ := BuildWARPBaseParams("awg", "8.6.112.164:2408", 1280)
	if p3.PrivateKey != "main-priv" || p3.Address4 != "172.16.0.2" {
		t.Fatalf("没有前置账号时必须回落主账号，实际 priv=%q v4=%q", p3.PrivateKey, p3.Address4)
	}
	// 回落时 awg 参数仍要带上（否则混淆参数丢失、握手必失败）。
	if p3.Jc == 0 {
		t.Fatal("awg 的 jc 没渲染出来：混淆参数丢了")
	}
}

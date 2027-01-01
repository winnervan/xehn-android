package engine

import (
	"strings"
	"testing"
)

// TestEgressLeakSlash24IsNotLeak 是 0.2.164 的**行为合同**，也是这一版存在的唯一原因。
//
// 0.2.163 真机原文：
//
//	中继 kr-125.139.176.169-995 预热通过（第 3 个候选先到）
//	数据已通但出口 IP 125.139.176.170 与节点 125.139.176.169 不一致（疑似回退）
//	出口 IP 已补全：125.139.176.170 (KR) · Korea Telecom · AS4766 · 家宽
//	出口校验失败，已断熔：出口 IP 125.139.176.170 与节点 125.139.176.169 不一致
//	出口回退：为避免暴露真实出口，已断开连接；关闭系统 VPN
//
// 只差最后一位，而且查回来明明白白是 KR 家宽。熔断却把这条链掐了三遍，
// 用户完全上不了网。谁要是把「同一 /24」这一档删掉，这条用例立刻红。
func TestEgressLeakSlash24IsNotLeak(t *testing.T) {
	cases := []struct{ nodeID, exitIP, exitCountry string }{
		// 真机那一例，逐字复刻。
		{"kr-125.139.176.169-995", "125.139.176.170", "KR"},
		// 相邻地址、同段不同位。
		{"jp-118.240.250.95-1343", "118.240.250.1", "JP"},
		{"kr-175.214.80.206-40862", "175.214.80.207", "KR"},
	}
	for _, c := range cases {
		if got := egressLeakFor(c.exitIP, c.exitCountry, c.nodeID, ""); got != "" {
			t.Errorf("节点 %s 出口 %s (%s) 被误判成回退：%q —— 这会让熔断掐断一条正常链路",
				c.nodeID, c.exitIP, c.exitCountry, got)
		}
	}
}

// TestEgressLeakSameCountryOtherSubnet 守「同国家不同网段」这一档。
//
// 家宽节点的出网地址经常根本不在同一段（运营商 NAT / 多出口 / 拨号池）。
// 只要国家对得上，就不能当回退 —— 否则熔断会继续误杀，只是换成另一种 IP 形态。
func TestEgressLeakSameCountryOtherSubnet(t *testing.T) {
	if got := egressLeakFor("121.130.55.7", "kr", "kr-125.139.176.169-995", ""); got != "" {
		t.Fatalf("同属 KR 的不同网段被误判成回退：%q", got)
	}
	// 大小写不该影响判断：节点 id 小写、trace 的 loc 大写是最常见的组合。
	if got := egressLeakFor("121.130.55.7", "KR", "kr-125.139.176.169-995", ""); got != "" {
		t.Fatalf("大小写不同就判回退：%q", got)
	}
}

// TestEgressLeakStillCatchesRealRollback 守真正的回退必须仍然抓得住。
//
// 这条是 0.2.134 的原始动机，真机原文：
//
//	节点 jp-118.240.250.95，出口信息查回 116.18.91.65 (CN) Chinanet
//
// 用户要的是「家宽出口躲风控」。顶着日本家宽的名字、实际从中国电信出去，
// 比慢严重得多 —— 所以放宽 ② 的同时，这一档一个都不能松。
func TestEgressLeakStillCatchesRealRollback(t *testing.T) {
	got := egressLeakFor("116.18.91.65", "CN", "jp-118.240.250.95-1343", "")
	if got == "" {
		t.Fatal("真回退（JP 节点却从 CN 出去）没被抓住：这条链路会被静默放行")
	}
	// 原因里要带上两边，否则用户看不懂为什么被断。
	if !strings.Contains(got, "116.18.91.65") || !strings.Contains(got, "CN") {
		t.Fatalf("回退原因缺少对照信息：%q", got)
	}
	if !strings.Contains(got, "JP") {
		t.Fatalf("回退原因里没有节点国家：%q", got)
	}
}

// TestEgressLeakNoEvidenceMeansNoVerdict 守「没有证据就不判」。
//
// 方向是刻意选的：误断熔 = 用户完全不能用；漏报 = 少一句提示。
// 所以任何一边信息不全，都必须返回空（放行）。
func TestEgressLeakNoEvidenceMeansNoVerdict(t *testing.T) {
	cases := []struct {
		name                        string
		exitIP, exitCountry, nodeID string
	}{
		{"出口 IP 空", "", "KR", "kr-125.139.176.169-995"},
		{"节点 id 取不出 IP", "1.2.3.4", "CN", "kr-unknown"},
		{"节点 id 空", "1.2.3.4", "CN", ""},
		{"出口国家空", "1.2.3.4", "", "kr-125.139.176.169-995"},
		{"出口国家给了全名", "1.2.3.4", "South Korea", "kr-125.139.176.169-995"},
		{"节点 id 没有国家前缀", "1.2.3.4", "CN", "125.139.176.169-995"},
	}
	for _, c := range cases {
		if got := egressLeakFor(c.exitIP, c.exitCountry, c.nodeID, ""); got != "" {
			t.Errorf("%s：信息不全却给出了回退结论 %q —— 无证据就放行", c.name, got)
		}
	}
}

// TestEgressLeakIPv6IsNotSlash24 守 /24 判据不会把 IPv6 也当成「相邻」。
//
// 真机上 IPv6 只在少数链路开启。把 IPv6 前缀当成同段放行，等于给回退开了
// 一整条沉默的通道（IPv6 地址少、换一个前缀很容易，但那是另一个 AS 都可能）。
func TestEgressLeakIPv6IsNotSlash24(t *testing.T) {
	if sameIPv4Slash24("2606:4700::1", "2606:4700::2") {
		t.Fatal("IPv6 被当成同一 /24：/24 判据只对 IPv4 成立")
	}
	if sameIPv4Slash24("", "") {
		t.Fatal("两个空串被当成同一 /24")
	}
	if sameIPv4Slash24("1.2.3.4", "1.2.3") {
		t.Fatal("非法地址被当成同一 /24")
	}
	// 跨 /24 必须为 false，否则 ② 会把回退也一起放行。
	if sameIPv4Slash24("125.139.176.169", "125.139.177.169") {
		t.Fatal("跨 /24 被当成同一段：家宽放行会变成「全网段放行」")
	}
}

// TestNodeCountryFromID 钉住 id 解析：格式固定 cc-ip-port。
func TestNodeCountryFromID(t *testing.T) {
	ok := map[string]string{
		"kr-125.139.176.169-995": "KR",
		"jp-118.240.250.95-1343": "JP",
		"us-1.2.3.4-443":         "US",
	}
	for in, want := range ok {
		if got := nodeCountryFromID(in); got != want {
			t.Errorf("%q → %q，应为 %q", in, got, want)
		}
	}
	// 取不出来一律空串（= 没有证据），不许猜。
	for _, in := range []string{"", "-1.2.3.4-443", "abc-1.2.3.4-443", "k-1.2.3.4-443", "125.139.176.169-995"} {
		if got := nodeCountryFromID(in); got != "" {
			t.Errorf("%q → %q，取不出国家时应为空", in, got)
		}
	}
}

// TestEgressLeakCarriesWarpVerdict 钉住 0.2.245 真机那一例：国家不符的结论里
// 必须带 warp=，让「真回退到前置 WARP」和「中继出口与 GeoIP 库不一致」分得开；
// 同时判定本身不因 warp 改变（三档都仍判回退，测试不变弱）。
func TestEgressLeakCarriesWarpVerdict(t *testing.T) {
	const exitIP, exitCountry, nodeID = "14.241.241.129", "VN", "kr-183.101.245.95-443"
	on := egressLeakFor(exitIP, exitCountry, nodeID, "on")
	if !strings.Contains(on, "warp=on") || strings.Contains(on, "warp=off") {
		t.Fatalf("warp=on 的结论没写对：%q", on)
	}
	off := egressLeakFor(exitIP, exitCountry, nodeID, "off")
	if !strings.Contains(off, "warp=off") {
		t.Fatalf("warp=off 的结论没写对：%q", off)
	}
	unknown := egressLeakFor(exitIP, exitCountry, nodeID, "")
	if !strings.Contains(unknown, "warp=未取到") {
		t.Fatalf("没拿到 warp= 时应写明未知：%q", unknown)
	}
	for _, warp := range []string{"on", "off", "", "ON", " off "} {
		if egressLeakFor(exitIP, exitCountry, nodeID, warp) == "" {
			t.Fatalf("warp=%q 时国家不符仍应判回退（warp 只进文案，不改判定）", warp)
		}
	}
}

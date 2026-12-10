package warp

import "testing"

// TestHeuristicClassNeedsEvidence 钉住「不猜家宽」这条规矩。
//
// 背景：老实现是「不是机房就当住宅」，ip-api/ipwho 整轮不可用的那天（真机
// 2026-12-09 09:4x），98 个节点里 82 个被打成家宽 —— 其中有连不上的、也有
// 16 KB/s 的。0.2.129 起「家宽优先且择优不得降级」是硬约束，假家宽会被一直用下去。
func TestHeuristicClassNeedsEvidence(t *testing.T) {
	cases := []struct {
		name string
		asn  string
		blob string
		want string
	}{
		{"云厂商 ASN → 机房", "AS16509", "", "datacenter"},
		{"机房关键词 → 机房", "AS999999", "vultr holdings", "datacenter"},
		{"住宅 ASN（KT）→ 家宽", "AS4766", "", "residential"},
		{"住宅品牌 → 家宽", "AS999999", "sk broadband co.,ltd", "residential"},
		// 这一格是关键：既不是云厂商、也没品牌/ASN 证据 → 不许猜成家宽。
		{"无证据 → 未分类", "AS64555", "sdcc japan-west area", "unknown"},
		{"连 ASN 都没有 → 未分类", "", "", "unknown"},
	}
	for _, c := range cases {
		if got := heuristicClass(c.asn, c.blob); got != c.want {
			t.Fatalf("%s（asn=%q blob=%q）→ %q，期望 %q", c.name, c.asn, c.blob, got, c.want)
		}
	}
}

// TestResidentialASNIsNotDatacenter 防「两边都命中」时判成家宽：
// 正面证据不能盖过云厂商 ASN。
func TestResidentialASNIsNotDatacenter(t *testing.T) {
	if heuristicClass("AS13335", "korea telecom") != "datacenter" {
		t.Fatal("云厂商 ASN 必须优先判机房，即使文本里出现住宅品牌")
	}
}
package engine

import "testing"

// 样本全部来自真机日志（2026-12-09 05:07，124 个 VPN Gate 节点一轮测速）。
func TestClassifyProbeError(t *testing.T) {
	cases := []struct {
		msg  string
		want probeKind
		why  string
	}{
		{"", probeKindOK, "没有错误就是成功"},
		{
			"OpenVPN 握手失败: read hard reset response after 0 retransmits: context deadline exceeded",
			probeKindNoReply,
			"0 次重传 = 节点没应声（同一轮 76 个节点经同一条前置连通，前置没问题）",
		},
		{
			"OpenVPN 握手失败: read hard reset response after 11 retransmits: context deadline exceeded",
			probeKindRetransmit,
			"11 次重传 = 我们掐早了，不是节点的结论",
		},
		{
			"OpenVPN 握手失败: openvpn authentication failed: AUTH_FAILED",
			probeKindAuth,
			"节点明确拒绝",
		},
		{
			"经 WARP 连接节点失败: context deadline exceeded",
			probeKindUnderlay,
			"外层没拨出去",
		},
		{
			"前置未开启 UDP 转发",
			probeKindUnderlay,
			"前置能力不足",
		},
		{"OpenVPN 握手失败: context deadline exceeded", probeKindRetransmit,
			"没有重传计数，保守留在未判定"},
	}
	for _, c := range cases {
		if got := classifyProbeError(c.msg); got != c.want {
			t.Fatalf("%q → %v，期望 %v（%s）", c.msg, got, c.want, c.why)
		}
	}
}

// 反向约束：**不许**把 0 次重传算成「我们没等够」（那样它们会永远不被记账、
// 每轮再烧 12s），也不许把 ≥1 次重传算成节点的结论（那会误杀慢节点，
// 用户明确要求过「不允许误杀」）。
func TestClassifyProbeErrorKeepsNoKill(t *testing.T) {
	if classifyProbeError("read hard reset response after 3 retransmits: context deadline exceeded") == probeKindNoReply {
		t.Fatal("重传过就不该判成「节点没应声」")
	}
	if classifyProbeError("read hard reset response after 0 retransmits: context deadline exceeded") != probeKindNoReply {
		t.Fatal("0 次重传必须单独成一档")
	}
}

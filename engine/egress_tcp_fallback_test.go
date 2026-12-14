package engine

import (
	"testing"

	"github.com/xhwarp/android-engine/warp"
)

func cand(id, proto string) egressCandidate {
	return egressCandidate{id: id, cfg: warp.OpenVPNConfig{Proto: proto}}
}

// TestOrderCandidatesByProto 钉住「全灭后优先 TCP 中继」（0.2.189）。
//
// 背景：Kotlin 侧 `udpFirst` 把 udp 节点排在 24 个候选最前，引擎只取前 3 个，
// 于是 **TCP 传输的中继从来没被试过**。而 0.2.185/0.2.186 真机里：
//
//	[tunnel] OpenVPN 出口：中继 jp-160.86.192.75-1195 未能起来（20s… Timeout）
//	[tunnel] OpenVPN 出口：中继 jp-92.202.74.220-1195 未能起来（20s… Timeout）
//	[tunnel] OpenVPN 出口：中继 jp-118.240.250.95-1343 未能起来（20s… Timeout）
//	[vpngate] 经 WARP 抓取 VPN Gate…            ← 同一前置的 TCP/HTTPS 全通
//
// 全灭之后给 TCP 一次机会，是这类时段唯一的自救路。
func TestOrderCandidatesByProto(t *testing.T) {
	in := []egressCandidate{
		cand("jp-a", "udp"), cand("jp-b", "udp"), cand("jp-c", "tcp"),
		cand("jp-d", "udp"), cand("jp-e", "tcp"),
	}
	// 不要求 TCP 时：原样不动（顺序就是 Kotlin 的排序，不许篡改）。
	got := orderCandidatesByProto(in, false)
	for i := range in {
		if got[i].id != in[i].id {
			t.Fatalf("wantTCP=false 时不许重排：%v", ids(got))
		}
	}
	// 要求 TCP：tcp 全部提前，且各自保持原相对顺序。
	got = orderCandidatesByProto(in, true)
	want := []string{"jp-c", "jp-e", "jp-a", "jp-b", "jp-d"}
	if len(got) != len(want) {
		t.Fatalf("数量不该变：%v", ids(got))
	}
	for i, id := range want {
		if got[i].id != id {
			t.Fatalf("应为 %v，实际 %v", want, ids(got))
		}
	}
	// 全是 udp / 全是 tcp / 单元素：原样返回，且不 panic。
	for _, pool := range [][]egressCandidate{
		{cand("a", "udp"), cand("b", "udp")},
		{cand("a", "tcp"), cand("b", "tcp")},
		{cand("a", "udp")},
		{},
	} {
		got := orderCandidatesByProto(pool, true)
		if len(got) != len(pool) {
			t.Fatalf("数量不该变：%v", ids(got))
		}
	}
}

func ids(list []egressCandidate) []string {
	out := make([]string, 0, len(list))
	for _, c := range list {
		out = append(out, c.id)
	}
	return out
}

// TestTCPFallbackFlagTTL 守「全灭标记只活 10 分钟、成功即清」。
func TestTCPFallbackFlagTTL(t *testing.T) {
	b := newWarpBackend("/tmp")
	if b.tcpFallbackWanted() {
		t.Fatal("新后端不该偏爱 TCP 中继")
	}
	b.noteAllOpenVPNFailed()
	if !b.tcpFallbackWanted() {
		t.Fatal("刚全灭过，应优先 TCP 中继")
	}
	b.noteOpenVPNSuccess()
	if b.tcpFallbackWanted() {
		t.Fatal("连上之后不该再偏爱 TCP")
	}
}

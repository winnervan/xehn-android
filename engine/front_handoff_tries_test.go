package engine

import "testing"

// TestFrontHandoffTriesFor 钉住「本轮允许几次换前置端点重来」（0.2.184）。
//
// 真机 0.2.183 原文（同一节点、候选 1 个，两次都是它）：
//
//	[tunnel] 出口候选 1 个（首选 kr-125.141.9.212-50366 + 0 个备选中继）
//	[tunnel] OpenVPN 出口：中继 kr-125.141.9.212-50366 未能起来（出口在 12s 内没能开始转发: Timeout）
//	[tunnel] 中继全灭但前置一直在抖（最大心跳 739 ms ≥ 500 ms）：换端点重来而不是换节点
//	[tunnel] OpenVPN 出口：中继 kr-125.141.9.212-50366 未能起来（出口在 8s 内没能开始转发: Timeout）
//	[diag]   连接结束（成功=false） … 耗时=45.2s
//
// 换前置端点重来的意义是「换一个前置去救这条中继」；只有一个候选时，
// 换了前置拨的还是同一条已经判死的中继 —— 45 秒买到了同一个结论。
func TestFrontHandoffTriesFor(t *testing.T) {
	if got := frontHandoffTriesFor(1, true); got != 1 {
		t.Fatalf("单候选且刚失败过：不该再换前置端点（应为 1 次），实际 %d", got)
	}
	cases := []struct {
		name       string
		candidates int
		failed     bool
	}{
		{"单候选但没失败过", 1, false},
		{"两个候选，其中一个刚失败", 2, true},
		{"三个候选", 3, false},
		{"零候选（防御）", 0, false},
	}
	for _, c := range cases {
		if got := frontHandoffTriesFor(c.candidates, c.failed); got != frontHandoffTries {
			t.Errorf("%s：应保持默认 %d 次，实际 %d", c.name, frontHandoffTries, got)
		}
	}
	if frontHandoffTries < 2 {
		t.Logf("提示：frontHandoffTries=%d，若将来改成 1 次，这个用例的语义要重写", frontHandoffTries)
	}
}

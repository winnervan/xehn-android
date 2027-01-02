package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestCandidateWarmupBudgetErrorCarriesSummary 钉住 0.2.248：预算用尽那行必须带
// 本轮候选数、并行路数、通过与失败候选摘要 —— 0.2.247 真机 3/6 次首轮耗满 13s，
// 日志里只有一句「预算用尽」，看不出这一轮试了谁、怎么失败的、次轮是不是同一批。
func TestCandidateWarmupBudgetErrorCarriesSummary(t *testing.T) {
	var lines []string
	sum := candidateWarmupSummary{
		candidates: 24,
		spawned:    10,
		passed:     1,
		failed:     []string{"kr-1.2.3.4-443: Timeout", "jp-5.6.7.8-1194: no handshake"},
	}
	err := candidateWarmupBudgetError(context.Background(), 13*time.Second, sum,
		func(s string) { lines = append(lines, s) })
	if err == nil || !errors.Is(err, errCandidateWarmupBudget) {
		t.Fatalf("应返回候选握手预算哨兵错误，实际 %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("应只打一行预算用尽日志，实际 %d 行", len(lines))
	}
	got := lines[0]
	for _, want := range []string{
		"本轮候选 24 个", "已并行 10 路", "预热通过 1 个", "失败 2 个",
		"kr-1.2.3.4-443: Timeout", "jp-5.6.7.8-1194: no handshake",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("预算用尽行缺少 %q：%s", want, got)
		}
	}
}

// TestCandidateWarmupSummaryDescribeTruncates 钉住失败列表最多列 6 个：
// 一行日志不能被几十个候选撑爆（其余只报总数）。
func TestCandidateWarmupSummaryDescribeTruncates(t *testing.T) {
	var failed []string
	for i := 0; i < 9; i++ {
		failed = append(failed, fmt.Sprintf("node-%d: Timeout", i))
	}
	got := candidateWarmupSummary{failed: failed}.describe()
	if !strings.Contains(got, "node-5: Timeout") {
		t.Errorf("前 6 个失败应列出：%s", got)
	}
	if strings.Contains(got, "node-6: Timeout") {
		t.Errorf("第 7 个起不该再逐条列出：%s", got)
	}
	if !strings.Contains(got, "等共 9 个") {
		t.Errorf("截断后应写总数：%s", got)
	}
}

// TestCandidateWarmupBudgetErrorParentCancelWins 钉住：父 ctx 自己取消时原样返回
// 取消原因、不打「预算用尽」—— 用户取消不是候选的结论。
func TestCandidateWarmupBudgetErrorParentCancelWins(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var lines []string
	err := candidateWarmupBudgetError(ctx, 13*time.Second, candidateWarmupSummary{},
		func(s string) { lines = append(lines, s) })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled，实际 %v", err)
	}
	if len(lines) != 0 {
		t.Fatalf("父 ctx 取消时不该打预算用尽：%v", lines)
	}
}

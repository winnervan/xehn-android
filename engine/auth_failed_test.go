package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestProbeFailureBucketsIncludeAuthFailed 钉住 0.2.225 的新分桶：
// AUTH_FAILED 与无响应/超时/前置未接通各自计数，旧文案前缀保持不变。
func TestProbeFailureBucketsIncludeAuthFailed(t *testing.T) {
	got := formatProbeFailureBuckets(3, 2, 1, 4)
	const want = "失败分桶：节点无响应 3（0 次重传）· 未判定-超时 2 · 前置未接通 1 · AUTH_FAILED 4"
	if got != want {
		t.Fatalf("分桶摘要不对：\n got=%q\nwant=%q", got, want)
	}
	if line := formatProbeFailureBuckets(0, 0, 0, 0); line != "" {
		t.Fatalf("没有任何失败时不该打分桶：%q", line)
	}
	if line := formatProbeFailureBuckets(0, 0, 0, 5); !strings.Contains(line, "AUTH_FAILED 5") {
		t.Fatalf("只有 AUTH_FAILED 时也要有分桶：%q", line)
	}
	// 兼容旧前缀：Kotlin 只展示字符串，但旧解析/检索不应因新增一栏失效。
	for _, old := range []string{"节点无响应 %d（0 次重传）", "未判定-超时", "前置未接通"} {
		if !strings.Contains(strings.ReplaceAll(want, "%d", "3"), strings.ReplaceAll(old, "%d", "3")) &&
			!strings.Contains(want, old) {
			t.Fatalf("旧分桶文案被改动了：缺 %q（%q）", old, want)
		}
	}
}

// TestWithAuthFailedHintPreservesWrap 钉住：附加 AUTH_FAILED 提示后 %w 链仍成立。
func TestWithAuthFailedHintPreservesWrap(t *testing.T) {
	base := fmt.Errorf("试了 3 个 OpenVPN 中继都没能开始转发（最后一个错误：%w）", errWarpBaseNoDataPlane)
	err := withAuthFailedHint(base, 3)
	if !errors.Is(err, errWarpBaseNoDataPlane) {
		t.Fatalf("附加提示后 errors.Is 丢了：%v", err)
	}
	if !strings.Contains(err.Error(), "（含 3 条 AUTH_FAILED：节点凭据被拒）") {
		t.Fatalf("错误串缺 AUTH_FAILED 提示：%q", err.Error())
	}
	if withAuthFailedHint(base, 0) != base {
		t.Fatalf("没有 AUTH_FAILED 时不该包一层")
	}
	if withAuthFailedHint(nil, 2) != nil {
		t.Fatalf("nil error 不应被包")
	}
}

// TestAuthFailedCooldownIndependentOfWarmupUndo 钉住 0.2.225 的边界：
// AUTH_FAILED 冷却独立于 ovpnFailed；抖动轮撤销网络失败时不撤销它。
func TestAuthFailedCooldownIndependentOfWarmupUndo(t *testing.T) {
	var b warpBackend
	b.markOpenVPNAuthFailed("kr-auth")
	b.beginWarmupRound()
	b.markOpenVPNFailed("kr-net")
	b.noteWarmupMarked("kr-net")

	if got := b.openVPNRecentlyFailed("kr-auth"); got {
		t.Fatal("AUTH_FAILED 不应写进网络失败记忆 ovpnFailed")
	}
	if !b.openVPNAuthCooling("kr-auth") {
		t.Fatal("AUTH_FAILED 应进入独立冷却")
	}

	b.undoWarmupRoundMarks()
	if b.openVPNRecentlyFailed("kr-net") {
		t.Fatal("抖动轮应撤销本轮网络失败记忆")
	}
	if !b.openVPNAuthCooling("kr-auth") {
		t.Fatal("抖动轮不应撤销 AUTH_FAILED 冷却")
	}

	// 冷却中的候选只垫后、不删除，且不写进 ovpnFailed。
	ids := b.freshOpenVPNIDs([]string{"kr-auth", "kr-net", "kr-ok"}, func(string) {})
	if len(ids) != 3 || ids[len(ids)-1] != "kr-auth" {
		t.Fatalf("AUTH_FAILED 冷却候选应垫到最后且不丢候选：%v", ids)
	}
	if b.openVPNRecentlyFailed("kr-auth") {
		t.Fatal("排序不应把 AUTH_FAILED 写进网络失败记忆")
	}

	// 成功连接/探测成功后可清掉该节点的凭据冷却。
	b.clearOpenVPNAuthFailed("kr-auth")
	if b.openVPNAuthCooling("kr-auth") {
		t.Fatal("clearOpenVPNAuthFailed 后不应仍在冷却")
	}

	// 冷却过 TTL 后自动失效（用直接写时间模拟，不 sleep）。
	b.mu.Lock()
	b.ovpnAuthFailed["kr-old"] = time.Now().Add(-(openvpnAuthCoolTTL + time.Second))
	b.mu.Unlock()
	if b.openVPNAuthCooling("kr-old") {
		t.Fatal("超过冷却期后不应仍算 AUTH_FAILED 冷却")
	}
}

package engine

import (
	"strings"
	"testing"
	"time"
)

// TestFreshOpenVPNIDsKeepsCandidates 是 0.2.162 的**行为合同**，两条一起守：
//
//	① 失败过的候选**不许被删**（可以垫后，不能消失）——
//	   用户可能刚切到一个整体抖动的国家，删候选就等于「再点一次连接」没东西可试；
//	② 失败过的候选**必须垫到最后**，且报告里说清「窗口会缩短」——
//	   0.2.160 的真机失败轮（3 中继 31.6s / 2 中继 38.4s）正是同一批死中继
//	   按原顺序被重放了一遍。
//
// 以前「全都失败过」会整体清空记忆再原样返回，等于上一轮的失败一条都没学到。
// 谁要是把清空记忆那个分支加回来，这条用例立刻红。
func TestFreshOpenVPNIDsKeepsCandidates(t *testing.T) {
	now := time.Now()
	b := &warpBackend{}
	b.mu.Lock()
	b.ovpnFailed = map[string]time.Time{
		"kr-dead-1": now,
		"kr-dead-2": now,
	}
	b.mu.Unlock()

	var lines []string
	report := func(s string) { lines = append(lines, s) }

	ids := []string{"kr-dead-1", "kr-ok-1", "kr-dead-2", "kr-ok-2"}
	got := b.freshOpenVPNIDs(ids, report)

	if len(got) != len(ids) {
		t.Fatalf("候选数不该变：来 %d 个，回 %d 个（%v）", len(ids), len(got), got)
	}
	if got[0] != "kr-ok-1" || got[1] != "kr-ok-2" {
		t.Fatalf("新鲜的候选必须排前面，实际 %v", got)
	}
	if got[2] != "kr-dead-1" || got[3] != "kr-dead-2" {
		t.Fatalf("失败过的候选必须垫后（且保持原相对顺序），实际 %v", got)
	}
	// 记忆不许被清空：清掉就等于下一轮又从头重放。
	b.mu.Lock()
	left := len(b.ovpnFailed)
	b.mu.Unlock()
	if left != 2 {
		t.Fatalf("失败记忆不该被清空，还剩 %d 条", left)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "垫到最后") {
		t.Fatalf("报告里要说清垫后这件事，实际 %v", lines)
	}
}

// TestFreshOpenVPNIDsAllFailedKeepsOrder 守「全都失败过」这条边界。
//
// 此时没有新鲜候选可以提上来，顺序只能沿用旧顺序（排序本身没有信息量），
// 但两条底线不能破：候选一个都不许少，记忆一条都不许清 —— 提速靠的是
// nativeOpenVPNWarmupWindowDead 缩短窗口，不是靠把候选扔掉重来。
func TestFreshOpenVPNIDsAllFailedKeepsOrder(t *testing.T) {
	now := time.Now()
	b := &warpBackend{}
	b.mu.Lock()
	b.ovpnFailed = map[string]time.Time{
		"kr-a": now,
		"kr-b": now,
		"kr-c": now,
	}
	b.mu.Unlock()

	var lines []string
	got := b.freshOpenVPNIDs([]string{"kr-a", "kr-b", "kr-c"},
		func(s string) { lines = append(lines, s) })

	if len(got) != 3 || got[0] != "kr-a" || got[1] != "kr-b" || got[2] != "kr-c" {
		t.Fatalf("全失败时应保持旧顺序，实际 %v", got)
	}
	b.mu.Lock()
	left := len(b.ovpnFailed)
	b.mu.Unlock()
	if left != 3 {
		t.Fatalf("全失败也不许清空记忆，还剩 %d 条", left)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "预热窗口缩到") {
		t.Fatalf("报告里要说明窗口会缩短，实际 %v", lines)
	}
}

// TestOpenVPNRecentlyFailedWindow 守「短窗口只给真的刚失败过的节点」。
//
// 这条判据决定并行预热里每个候选拿到 20s 还是 8s：
//
//	TTL 内失败过 → true（短窗，别让它把失败轮再拖满）
//	TTL 外（记过但过期）→ false（给满窗，别冤枉只是上次抖过的节点）
//	从没记过 → false（给满窗，新候选必须有机会自证）
//
// 短窗取 8s 的下限依据在 nativeOpenVPNWarmupWindowDead 的注释里（成功轮最快 6.5s）。
func TestOpenVPNRecentlyFailedWindow(t *testing.T) {
	b := &warpBackend{}
	b.mu.Lock()
	b.ovpnFailed = map[string]time.Time{
		"kr-fresh-fail": time.Now(),
		"kr-old-fail":   time.Now().Add(-openvpnFailTTL - time.Minute),
	}
	b.mu.Unlock()

	if !b.openVPNRecentlyFailed("kr-fresh-fail") {
		t.Fatalf("TTL 内失败过应判 true")
	}
	if b.openVPNRecentlyFailed("kr-old-fail") {
		t.Fatalf("TTL 外不该判 true（否则一个上次抖过的健康节点会被永远给短窗）")
	}
	if b.openVPNRecentlyFailed("kr-never-seen") {
		t.Fatalf("没记过的节点不该判 true")
	}
	if b.openVPNRecentlyFailed("") {
		t.Fatalf("空 id 不该判 true")
	}
	// 短窗必须真的比满窗短，否则这整套判断没有意义。
	if nativeOpenVPNWarmupWindowDead >= nativeOpenVPNWarmupWindow {
		t.Fatalf("短窗 %v 必须小于满窗 %v",
			nativeOpenVPNWarmupWindowDead, nativeOpenVPNWarmupWindow)
	}
}

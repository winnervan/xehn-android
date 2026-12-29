package warp

import (
	"os"
	"strings"
	"testing"
	"time"
)

// 0.2.191：地板是优化项，不是「连不上」的理由。
//
// 真机 0.2.190（Psiphon 模式两份日志）：
//
//	[vpn] 连接中…已等待 50s
//	8.6.112.229:2408 上游实测 ≈920 KB/s（低于 1464 KB/s 地板），换下一个端点…
//	8.35.211.42:2408 上游实测 ≈351 KB/s（低于 1464 KB/s 地板），换下一个端点…
//	[diag] 连接结束（成功=true）… 耗时=112.0s
//
// 60 秒预算已经烧掉大半，仍在为「更快的端点」继续抽奖。
func TestSpeedFloorRelaxed(t *testing.T) {
	cases := []struct {
		name    string
		elapsed time.Duration
		budget  time.Duration
		want    bool
	}{
		{"60s 预算、才过 30s：继续找快的", 30 * time.Second, 60 * time.Second, false},
		{"60s 预算、过了 2/3：先拉起链路", 40 * time.Second, 60 * time.Second, true},
		{"60s 预算、已 55s：先拉起链路", 55 * time.Second, 60 * time.Second, true},
		{"90s 预算、才过 45s：继续找快的", 45 * time.Second, 90 * time.Second, false},
		{"90s 预算、过了 2/3：先拉起链路", 60 * time.Second, 90 * time.Second, true},
		// 短预算永远不放宽：这种预算本来就扫不到「遍试候选」那一步。
		{"20s 预算、已 15s：短预算不放宽", 15 * time.Second, 20 * time.Second, false},
		{"30s 预算、已 25s：绝对下限 20s 生效", 25 * time.Second, 30 * time.Second, true},
		{"预算为 0：不判", 100 * time.Second, 0, false},
	}
	for _, c := range cases {
		if got := speedFloorRelaxed(c.elapsed, c.budget); got != c.want {
			t.Errorf("%s：speedFloorRelaxed(%v, %v) = %v，期望 %v",
				c.name, c.elapsed, c.budget, got, c.want)
		}
	}
}

// 黄金形状：放宽之后**不许**再出现「换下一个端点」那一行 —— 两行同时出现
// 意味着放宽没生效，用户又要多等一个窗口。
func TestSpeedFloorRelaxIsWiredIntoSelection(t *testing.T) {
	src, err := os.ReadFile("session.go")
	if err != nil {
		t.Fatalf("read session.go: %v", err)
	}
	text := string(src)
	relaxExpr := "speedFloorRelaxed(time.Since(selectStart), o.Budget) {"
	if !strings.Contains(text, relaxExpr) {
		t.Fatal("端点选择必须按已等待时间判断要不要放弃地板")
	}
	// 放宽分支必须先于「换下一个端点」的 continue，否则永远不会走到。
	// 0.2.235：测不出来时也会走放宽分支，所以这里只检查调用仍在且排在后面。
	relaxAt := strings.Index(text, relaxExpr)
	nextAt := strings.Index(text, "（低于 %d KB/s 地板），换下一个端点…")
	if relaxAt < 0 || nextAt < 0 || relaxAt > nextAt {
		t.Fatal("放宽判定必须排在「换下一个端点」之前")
	}
}

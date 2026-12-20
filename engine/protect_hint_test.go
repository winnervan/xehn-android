package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/xhwarp/android-engine/warp"
)

func TestProtectDelta(t *testing.T) {
	if got := protectDelta(10, 5); got != 5 {
		t.Fatalf("protectDelta(10,5)=%d，应为 5", got)
	}
	if got := protectDelta(5, 10); got != 0 {
		t.Fatalf("protectDelta(5,10)=%d，应饱和到 0", got)
	}
	if got := protectDelta(5, 5); got != 0 {
		t.Fatalf("protectDelta(5,5)=%d，应为 0", got)
	}
}

func TestFormatProtectClassDelta(t *testing.T) {
	base := map[string]warp.ProtectClassStats{
		"dial_target": {OK: 1, Fail: 1},
		"loopback":    {OK: 2},
		"unknown":     {Fail: 3},
	}
	cur := map[string]warp.ProtectClassStats{
		"dial_target": {OK: 4, Fail: 3},
		"loopback":    {OK: 2}, // 没变，不该出现
		"unknown":     {Fail: 5},
	}
	got := formatProtectClassDelta(base, cur)
	want := "dial_target=3/2,unknown=0/2"
	if got != want {
		t.Fatalf("分类增量 = %q，应为 %q（按类名排序、只列有变化的类）", got, want)
	}
	if got := formatProtectClassDelta(base, base); got != "无" {
		t.Fatalf("没有变化时应为「无」，实际 %q", got)
	}
	if got := formatProtectClassDelta(nil, nil); got != "无" {
		t.Fatalf("空 map 应为「无」，实际 %q", got)
	}
}

func TestWithProtectFailureHint(t *testing.T) {
	baseErr := fmt.Errorf("%w：前置探测失败", errWarpBaseNoDataPlane)

	// nil 安全。
	if err := withProtectFailureHint(nil, warp.ProtectSnapshot{}, warp.ProtectSnapshot{}); err != nil {
		t.Fatalf("nil 应返回 nil，实际 %v", err)
	}

	// 本轮没有新增失败：原样返回（不反复提示累计的 95）。
	base := warp.ProtectSnapshot{OK: 87, Fail: 95, FirstFail: "8.6.112.156:2408"}
	same := warp.ProtectSnapshot{OK: 120, Fail: 95, FirstFail: "8.6.112.156:2408", LastFail: "8.6.112.156:2408"}
	if got := withProtectFailureHint(baseErr, base, same); got != baseErr {
		t.Fatalf("本轮无新增失败应原样返回，实际 %v", got)
	}

	// 有新增失败：附提示，且 %w 语义不变。
	cur := warp.ProtectSnapshot{
		OK: 100, Fail: 98,
		FirstFail: "8.6.112.156:2408", LastFail: "8.6.112.156:2408",
		ByClass: map[string]warp.ProtectClassStats{
			"dial_target": {OK: 13, Fail: 3},
		},
	}
	got := withProtectFailureHint(baseErr, base, cur)
	if !errors.Is(got, errWarpBaseNoDataPlane) {
		t.Fatalf("包装后 errors.Is 失效：%v", got)
	}
	s := got.Error()
	for _, want := range []string{"本轮另有 3 个", "dial_target=13/3", "8.6.112.156:2408"} {
		if !strings.Contains(s, want) {
			t.Fatalf("提示缺少 %q：%s", want, s)
		}
	}
}

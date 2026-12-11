package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/subout"
)

// TestWarpBaseNoDataPlaneIsDistinguishable 钉住「前置不转发」必须能被上层认出来。
//
// 这条错误是 0.2.157 「换端点重来」的唯一开关：如果它被包成普通 error，上层就只能
// 整次连接失败，用户又要重头点一遍连接。所以这里不仅要 errors.Is 认得，被再包
// 一层也必须认得（probeWarpBaseDataPlane 自己就包了一层，调用链上还会再包）。
func TestWarpBaseNoDataPlaneIsDistinguishable(t *testing.T) {
	inner := fmt.Errorf("%w：%s", errWarpBaseNoDataPlane, "Timeout")
	if !errors.Is(inner, errWarpBaseNoDataPlane) {
		t.Fatal("本层包装后就认不出来了：上层无法换端点重来")
	}
	if !errors.Is(fmt.Errorf("启动内核: %w", inner), errWarpBaseNoDataPlane) {
		t.Fatal("再包一层就认不出来了：调用链上多一层包装就会丢掉重试能力")
	}
	if errors.Is(errors.New("别的事"), errWarpBaseNoDataPlane) {
		t.Fatal("任意错误都被当成「前置不转发」：会无脑换端点，掩盖真正的失败原因")
	}
	// 探针目标必须是内核里那条出站的名字，名字错了 ProbeProxyDelay 会返回
	// 「接口用不了」，同样会判成「前置不转发」—— 换端点白换。
	if subout.WarpBaseName == "" || strings.ContainsAny(subout.WarpBaseName, " /") {
		t.Fatalf("前置出站名 %q 可疑：REST 路径里会被转义或截断", subout.WarpBaseName)
	}
}

// TestFrontProbeBudget 钉住探测预算：要能在出口预热窗口里跑完，又不能太急。
//
// 真机数字：出口预热窗口 32 秒，「前置交接后不转发」要 30 秒才自愈。所以探测必须
// 明显短于 32 秒（否则等于没省时间），但单次也不能短到把「慢」当「坏」。
func TestFrontProbeBudget(t *testing.T) {
	const exitWarmup = 32 * time.Second
	perProbe := time.Duration(frontProbeTimeoutMs) * time.Millisecond
	if frontProbeTries < 1 || frontProbeTries > 6 {
		t.Fatalf("frontProbeTries=%d 不合理：1~6 次之间才既够判死又不至于拖太久", frontProbeTries)
	}
	if perProbe < 1*time.Second || perProbe > 6*time.Second {
		t.Fatalf("单次探测 %v 不合理：太短会把慢当坏，太长会吃掉出口预热窗口", perProbe)
	}
	if total := perProbe * time.Duration(frontProbeTries); total >= exitWarmup {
		t.Fatalf("探测总预算 %v 不小于出口预热窗口 %v：换了端点也来不及", total, exitWarmup)
	}
	if frontHandoffTries < 2 {
		t.Fatal("frontHandoffTries < 2：等于没有「换端点重来」这条路")
	}
	// 重试次数 × 出口预热窗口必须仍然在用户能接受的范围里（连接期间还有前置协商）。
	if worst := exitWarmup * time.Duration(frontHandoffTries); worst > 90*time.Second {
		t.Fatalf("最坏情况 %v 太长：用户会以为点连接没反应", worst)
	}
}

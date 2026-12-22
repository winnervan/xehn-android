package subout

import (
	"strings"
	"testing"
)

// TestStopUnbindsLogf 钉住 0.2.224：Stop 之后 mihomo 日志回调必须被换成空函数
// （不是 nil），退场的 WG/OpenVPN worker 日志不能再送进当前会话。
func TestStopUnbindsLogf(t *testing.T) {
	var got int
	SetLogf(func(string) { got++ })
	Stop()
	f, ok := logf.Load().(func(string))
	if !ok || f == nil {
		t.Fatal("Stop 后回调应是空函数（不是 nil，避免调用方 panic）")
	}
	f("late mihomo log")
	if got != 0 {
		t.Fatalf("Stop 后旧回调不应再收到日志，收到 %d 次", got)
	}
}

// TestEmitKernelDiagNoDuplicatePrefix 钉住 0.2.225 真机发现的问题：
// 启动诊断曾经打成「内核内核第 N 代已应用」—— 前缀在 emitKernelDiag 与调用
// 参数里各写了一次。启动/停止都必须只出现一次「内核」。
func TestEmitKernelDiagNoDuplicatePrefix(t *testing.T) {
	var lines []string
	SetLogf(func(s string) { lines = append(lines, s) })
	defer SetLogf(func(string) {})

	emitKernelDiag("第 7 代已应用")
	emitKernelDiag("第 7 代停止（旧 worker 待 GC 回收）")
	if len(lines) != 2 {
		t.Fatalf("应打出 2 行诊断，实际 %d：%v", len(lines), lines)
	}
	for _, line := range lines {
		if strings.Contains(line, "内核内核") {
			t.Fatalf("内核前缀重复：%q", line)
		}
		if !strings.HasPrefix(line, "[diag] 内核第 7 代") {
			t.Fatalf("诊断行格式不对：%q", line)
		}
	}
}

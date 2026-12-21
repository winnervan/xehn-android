package subout

import "testing"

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

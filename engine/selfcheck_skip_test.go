package engine

import (
	"os"
	"strings"
	"testing"
)

// TestSelfcheckSkipLogicUnchanged 守住「本进程 socket 不在隧道内 → selfcheck 跳过」
// 这条正确行为（0.2.226 不动它）：跳过判断必须在任何探测/结论之前，且仍只打跳过
// 日志、不写 verdict。
func TestSelfcheckSkipLogicUnchanged(t *testing.T) {
	src, err := os.ReadFile("selfcheck.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	skip := strings.Index(text, "warp.HostStackProbeInTunnel()")
	probe := strings.Index(text, "ProbeSystemTunnelBpsWithReason(")
	if skip < 0 || probe < 0 {
		t.Fatal("selfcheck.go 缺 HostStackProbeInTunnel 或探测调用")
	}
	if skip > probe {
		t.Fatal("selfcheck 跳过判断必须排在隧道探测之前")
	}
	for _, want := range []string{
		"本进程的 socket 不在隧道内（排除自身）",
		"此时量到的是直连速度，不能当隧道吞吐",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("selfcheck 跳过文案被改动，缺：%s", want)
		}
	}
}

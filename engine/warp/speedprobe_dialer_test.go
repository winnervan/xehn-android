package warp

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// 0.2.236：按指定出口拨号的测速器必须在拨号失败时快速返回并带上原因，
// 不能卡到整轮预算（后台 5 分钟测速靠它判断候选是否更快）。
func TestMeasureViaDialerDialError(t *testing.T) {
	start := time.Now()
	bps, why := MeasureViaDialer(
		context.Background(),
		func(context.Context) (net.Conn, error) { return nil, errors.New("fixture dial failed") },
		2, 100*time.Millisecond, 200*time.Millisecond, 2*time.Second,
	)
	if bps != 0 {
		t.Fatalf("拨号全失败时速度应为 0，实际 %d", bps)
	}
	if !strings.Contains(why, "fixture dial failed") {
		t.Fatalf("失败原因应保留拨号错误，实际 %q", why)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("拨号失败不应耗尽整轮预算：%s", elapsed)
	}
}

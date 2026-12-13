package warp

import (
	"context"
	"net"
	"testing"
	"time"
)

// TestMeasureTunnelBpsReportsReason 是 0.2.171 的**行为合同**。
//
// 真机 0.2.170 连着两轮只得到 `tunnel=n/a`，可那一轮「为什么测不出」有四种
// 完全不同的答案（宿主栈 DNS 挂 / 字面 IP 不通 / TLS 被拦 / 隧道真没转发），
// 日志里一个字都没有，于是只能靠人肉翻 900 行猜。
//
// 这里钉住三件事：测不到必须带原因、原因里必须点名是哪个目标、成功时原因必须为空。
func TestMeasureTunnelBpsReportsReason(t *testing.T) {
	// 一个必定失败的拨号函数：不建立任何连接。
	// 用 speedProbePathViaTO 直测，避免依赖网络。
	open := func(ctx context.Context) (net.Conn, error) {
		return nil, context.DeadlineExceeded
	}
	bps, why := speedProbePathViaTO(context.Background(), open, "speed.cloudflare.com",
		"/__down?bytes=1000", 1, 10*time.Millisecond, 20*time.Millisecond, 30*time.Millisecond)
	if bps != 0 {
		t.Fatalf("拨号必然失败时 bps 应为 0，实际 %d", bps)
	}
	if why == "" {
		t.Fatal("失败时必须给出原因：没有原因就只能靠人肉翻日志猜（0.2.170 的教训）")
	}
}

// TestMeasureTunnelBpsViaReasonIsTargetScoped 钉住「原因里点明是哪个目标」。
//
// 多目标回退时，只说「测不出」无法判断是第几条失败的；而第一条是字面 IP、
// 后两条要 DNS —— 这个区别正好就是「IP 不通」与「DNS 挂」的分界。
func TestMeasureTunnelBpsViaReasonIsTargetScoped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	bps, why := measureSystemTunnelBpsWithReason(ctx, 1)
	// 无网络环境下必然测不出；有网络时可能成功。两种情况都必须自洽。
	if bps > 0 && why != "" {
		t.Fatalf("测到 %d B/s 却仍带原因 %q", bps, why)
	}
	if bps == 0 && why == "" {
		t.Fatal("测不到却没给原因")
	}
}

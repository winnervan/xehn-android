package warp

import (
	"context"
	"testing"
	"time"
)

// 0.2.192：出口测速改走「本地 SOCKS」，先钉住地址口径。
//
// 为什么必须有这一条：App 侧原来直接用 Java URL 拨域名，宿主栈把它解析成
// **内核 fake-ip**（真机 0.2.191：`failed to connect to
// speed.cloudflare.com/198.19.0.8 ... after 5000ms` 成片出现），4 条流只有
// 1 条活下来，量到的是单流吞吐。走 SOCKS 时域名交给内核解析，不产生假地址 ——
// 但前提是这个地址真的可用（引擎在没连上时会填 "127.0.0.1:0"）。
func TestSocksAddrUsable(t *testing.T) {
	ok := []string{"127.0.0.1:1080", "127.0.0.1:46129", " 127.0.0.1:8080 "}
	for _, a := range ok {
		if got, yes := SocksAddrUsable(a); !yes {
			t.Errorf("%q 应可用，实际判为不可用", a)
		} else if a == " 127.0.0.1:8080 " && got != "127.0.0.1:8080" {
			t.Errorf("应去掉首尾空格，实际 %q", got)
		}
	}
	bad := []string{"", "   ", "127.0.0.1", "127.0.0.1:0", ":1080", "127.0.0.1:abc", "127.0.0.1:-1"}
	for _, a := range bad {
		if _, yes := SocksAddrUsable(a); yes {
			t.Errorf("%q 应判为不可用", a)
		}
	}
}

// 地址不可用时必须立刻返回 0，不许去拨（真机里那是每次连接都多一条噪音）。
func TestMeasureViaLocalSocksRejectsBadAddr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, a := range []string{"", "127.0.0.1:0"} {
		bps, why := MeasureViaLocalSocks(ctx, a, 4, time.Second)
		if bps != 0 {
			t.Fatalf("地址 %q 不可用时不该量出速度，got %d", a, bps)
		}
		if why == "" {
			t.Fatalf("地址 %q 不可用时要带原因", a)
		}
	}
}

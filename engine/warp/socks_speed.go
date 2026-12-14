package warp

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"
)

// socksAddrUsable 判断「本地 SOCKS 地址」能不能拿去测速。纯函数，便于用例钉住。
//
// 只认 host:port 且端口 > 0：引擎在没连上时会填 "127.0.0.1:0"（App 侧
// setSocksListen 就见过这种值），拿它去拨只会立刻失败，日志里还多一条噪音。
func socksAddrUsable(addr string) (string, bool) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", false
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		return "", false
	}
	if n, err := strconv.Atoi(port); err != nil || n <= 0 {
		return "", false
	}
	return addr, true
}

// MeasureViaLocalSocks 经「本地 SOCKS（经 WARP + 出口）」量一次下载吞吐，单位 B/s。
//
// 为什么不再让 App 自己拨域名（0.2.192）：
//
//	[vpn] 测速流中断：failed to connect to speed.cloudflare.com/198.19.0.8 (port 443)
//	      from /198.18.0.1 (port 54012) after 5000ms        ← 0.2.191 真机，成片出现
//
// `198.19.0.8` 是**内核 fake-ip**。App 侧用 Java 的 URL 直拨域名，宿主栈把这个
// 域名解析成假地址后就没人应答了（本进程的 socket 又不走 tun），只能等 5 秒超时。
// —— 4 条流里经常只有 1 条成功，量出来的是**单流**吞吐，于是 selfcheck 拿到一个
// 偏低的 egress 基线，判成 `verdict=egress_limited`（真机 0.2.191：egress=759KB/s）。
//
// 走 SOCKS 时域名由**内核自己解析**（SOCKS5 的 ATYP=域名，见 dialViaSOCKS），
// 永远不产生假地址，也不受「本进程 socket 是否在隧道内」影响：这条路上量到的
// 就是「出口节点 → Cloudflare」那一段，正是出口测速要的那个数。
func MeasureViaLocalSocks(
	ctx context.Context, socksAddr string, streams int, budget time.Duration,
) (int64, string) {
	addr, ok := socksAddrUsable(socksAddr)
	if !ok {
		return 0, "本地 SOCKS 地址不可用"
	}
	if budget <= 0 {
		budget = 12 * time.Second
	}
	dctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	target := net.JoinHostPort(probeSpeedHost, "443")
	open := func(d context.Context) (net.Conn, error) {
		return dialViaSOCKS(d, addr, target, speedProbeConnectTO)
	}
	return speedProbeViaTO(dctx, open, probeSpeedHost, streams,
		speedProbeWarmup, speedProbeWindow, speedProbeConnectTO)
}

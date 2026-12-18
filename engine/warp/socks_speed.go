package warp

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"
)

// SocksAddrUsable 判断「本地 SOCKS 地址」能不能拿去测速。纯函数，便于用例钉住。
//
// 只认 host:port 且端口 > 0：引擎在没连上时会填 "127.0.0.1:0"（App 侧
// setSocksListen 就见过这种值），拿它去拨只会立刻失败，日志里还多一条噪音。
func SocksAddrUsable(addr string) (string, bool) {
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
	// 窗口走共用访问器：与系统隧道测速逐字同源（见 SelfcheckProbeWindows）。
	warmup, window := SelfcheckProbeWindows()
	return MeasureViaLocalSocksTuned(ctx, socksAddr, streams, warmup, window, budget)
}

// MeasureViaLocalSocksTuned 是 MeasureViaLocalSocks 的可调版：预热段与采样窗都能指定。
//
// 存在的理由（0.2.204）：给「候选出口排名」用的量速必须**又快又便宜**
// （每条候选两秒左右），而通用版固定 800ms 预热 + 2s 采样 —— 这两段加起来
// 就已经 2.8s。0.2.203 正是踩了这个坑：排行给的预算 2.5s 比 2.8s 还小，
// 于是每条候选都在「预热刚结束、采样刚开始」时被 deadline 掐掉，理由写成
// 「测速被取消」。真机 0.2.203 第 3 轮原文（两条候选同一个死法）：
//
//	OpenVPN 出口：预热通过 2 条，按实测速度挑一条（每条量 2.5s，多花几秒）
//	OpenVPN 出口：候选 1/2 jp-219.104.134.176-26080 量不出速度（测速被取消），跳过
//	OpenVPN 出口：候选 2/2 jp-116.91.131.186-4528 量不出速度（测速被取消），跳过
//	并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
//
// 结果不但没挑成，还把两条**已经通过预热**的健康中继记进了失败记忆。
//
// budget 必须 > warmup + window + 建连时间，否则一定报「测速被取消」而不是
// 「没有数据」—— 这两者含义完全不同，别让调用方误读。engine 侧的
// rankWarmedRelays 参数由 TestRelayRankBudgetCoversProbeStages 钉住。
func MeasureViaLocalSocksTuned(
	ctx context.Context, socksAddr string, streams int,
	warmup, window, budget time.Duration,
) (int64, string) {
	addr, ok := SocksAddrUsable(socksAddr)
	if !ok {
		return 0, "本地 SOCKS 地址不可用"
	}
	if budget <= 0 {
		budget = 12 * time.Second
	}
	if warmup <= 0 {
		warmup = speedProbeWarmup
	}
	if window <= 0 {
		window = speedProbeWindow
	}
	dctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	target := net.JoinHostPort(probeSpeedHost, "443")
	open := func(d context.Context) (net.Conn, error) {
		return dialViaSOCKS(d, addr, target, speedProbeConnectTO)
	}
	return speedProbeViaTO(dctx, open, probeSpeedHost, streams,
		warmup, window, speedProbeConnectTO)
}

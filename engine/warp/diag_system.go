package warp

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"time"
)

// diagSystemOnce 每个进程只量一次：这是诊断，不是常驻功能。
var diagSystemOnce atomic.Bool

// DiagSystemTunnelSpeed 量一次「用户真正在用的那条路」——系统 tun——的下载吞吐。
//
// 为什么必须量它（2026-12-03 真机，0.2.107）：
//
// 同一场会话里，App 自己的数字是好的，用户测出来的是坏的：
//
//	17:12:15 8.6.112.15:2408 上游实测 ≈9615 KB/s，达标      ← 进程内 netstack，4 流
//	17:12:17 当前 awg 上游多流 ≈4194 KB/s                    ← 同上，复测
//	17:12:23 Psiphon 出口 152.42.191.179 (SG)
//	            用户用 Speedtest 测：下行 4 Mbps             ← 这条路只有 ≈500 KB/s
//
// 两个数字差 8 倍。可能的原因只有两类，但日志里分不出来：
//
//	A. 端点/运营商：这条 WARP 链路只有几百 KB/s；
//	B. 我们这一层：包从系统 tun 进来、经用户态转发出去这段慢（gVisor 窗口、
//	   MTU 分片、wireguard-go 单线程……）。
//
// 上面的 [diag] 走的是「进程内 netstack」，和用户实际走的路**不是同一条**：
// 用户的浏览器走的是系统 tun（fd 模式）。所以必须再量一次**宿主栈经 tun**：
//
//	[diag] 系统隧道 1 流 ≈ X KB/s，4 流 ≈ Y KB/s
//
// 判据：
//   - 系统隧道 ≈ 上游（都是几 MB/s）而用户仍说慢 → 瓶颈在浏览器那侧/单线程应用；
//   - 系统隧道只有几百 KB/s、上游却是几 MB/s → **B**，问题在我们这段转发，
//     换节点永远没用，别再让用户白试节点。
//   - 两者都只有几百 KB/s → **A**，端点/运营商，换节点才是正解。
func DiagSystemTunnelSpeed(ctx context.Context, report func(string)) {
	if report == nil {
		return
	}
	if !diagSystemOnce.CompareAndSwap(false, true) {
		return
	}
	one := measureSystemTunnelBps(ctx, 1)
	four := measureSystemTunnelBps(ctx, speedProbeStreams)
	if one <= 0 && four <= 0 {
		report("诊断：系统隧道吞吐测不出来（下载没数据，可能这条隧道确实不通或测速端点被墙）")
		return
	}
	report(fmt.Sprintf("诊断：系统隧道 1 流 ≈ %d KB/s，4 流 ≈ %d KB/s", one/1024, four/1024))
}

// ProbeSystemTunnelBps 是 measureSystemTunnelBps 的导出壳。
//
// [selfcheck]（engine/selfcheck.go）要在**每次连接**之后各量一次，不能共用
// DiagSystemTunnelSpeed 的「每进程一次」开关 —— 那个开关是给一次性诊断用的。
// 两个函数走同一条路径（宿主栈经系统 tun，故意不 protect 的 net.Dialer）。
func ProbeSystemTunnelBps(ctx context.Context, streams int) int64 {
	return measureSystemTunnelBps(ctx, streams)
}

// measureSystemTunnelBps 量一次「宿主栈经系统 tun」的下载吞吐，单位 B/s。
//
// 与 DiagSystemTunnelSpeed 走同一条路（故意不 protect 的 net.Dialer），但**不**
// 受 diagSystemOnce 限制：0.2.110 起 fd 模式连上之后用它给端点打分——这是用户
// 真实在走的那条路，比进程内 netstack 的预扫描更可信（0.2.108 真机两份口径
// 差 8 倍）。测不到返回 0。
// tunnelProbeTargets 是「宿主栈经系统 tun」测速的目标，**按顺序回退**（0.2.170）。
//
// 真机 0.2.169 三轮里有两轮是 `tunnel=n/a`：
//
//	[vpn] 测速流中断：failed to connect to speed.cloudflare.com/172.66.0.218 (port 443)
//	      from /198.18.0.1 after 5000ms
//	[selfcheck] egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
//
// 而同一份日志里 `1.1.1.1:443` 的连接一行接一行全是通的 —— 说明隧道在转发，
// 只是 **speed.cloudflare.com 那两个 IP（172.66.0.218 / 162.159.140.220）
// 这一轮连不上**。用一个目标量吞吐，目标一抖就整份诊断失真。
//
// 顺序有讲究：
//
//	① speed.cloudflare.com（现有，带回退任意播 IP）：一次 TLS + 连续下载，
//	   最快也最省，而且 0.2.169 第一轮它确实跑出过 1071 KB/s；
//	② proof.ovh.net：0.2.110 真机实测同一条订阅下单流跑过 3.4 MB/s，
//	   且它在 speedURLs 里被排在第一位（唯一被真机证明能出数据的源）；
//	③ cachefly：兜底，明文 HTTP 大文件。
//
// 后两个要 DNS。宿主栈 DNS 有时能有时不能 —— 所以放在 Cloudflare 之后：
// 只有在直连 IP 失败时才去试需要解析的目标。
var tunnelProbeTargets = []struct {
	host string
	path string
}{
	{"speed.cloudflare.com", "/__down?bytes=20000000"},
	{"proof.ovh.net", "/files/10Mb.dat"},
	// cachefly 已移除（0.2.172）：0.2.171 真机它在 DNS 上就 i/o timeout，
	// 而它每轮要白占 8 秒预算。两个源失败时第三个几乎不可能翻盘，
	// 留着一个「从来没成过」的目标只会拖长 [selfcheck]。
}

// SystemTunnelProbeHosts 返回隧道测速目标的主机名（0.2.224）。
//
// [selfcheck] 用它核对 mihomo 日志里有没有「tun 侧（198.18.0.1）→ 这些主机」
// 的 [TCP] 匹配记录：有就说明 tun 确实把包交给了内核、并命中了出口，
// tunnel=n/a 不能再写成「tun 没把包交给内核」。
func SystemTunnelProbeHosts() []string {
	out := make([]string, 0, len(tunnelProbeTargets))
	for _, t := range tunnelProbeTargets {
		out = append(out, t.host)
	}
	return out
}

// measureSystemTunnelBpsWithReason 是带失败原因的那一版（0.2.171）。
//
// 真机 0.2.170 只打了 `tunnel=n/a`，可是那一轮「为什么测不出」有四种完全不同的
// 答案，日志里一个字都没有：
//
//	① 宿主栈 DNS 挂了      → `Unable to resolve host "speed.cloudflare.com"`（本该由内核 fake-ip 应答）
//	② 字面 IP 这一轮不通    → `failed to connect to speed.cloudflare.com/162.159.140.220`
//	③ TLS 握手被拦          → 证书 / handshake 类错误
//	④ 隧道真的没转发        → 目标连上但读不到字节
//
// 四种的下一刀完全不同（修 DNS / 换 IP / 换目标 / 修转发）。所以把原因带出来。
func measureSystemTunnelBpsWithReason(ctx context.Context, streams int) (int64, string) {
	var lastWhy string
	// 每条目标各自一份预算：第一条 13s（拨号 3s + TLS 握手 5s + 预热 800ms +
	// 采样 2s，留够余量），后面只给 10s —— 到那时候已经是兜底，不该再让
	// 整份 [selfcheck] 拖过 30 秒。
	//
	// 0.2.222：窗口从 600ms/1200ms 改成 speedProbeWarmup/speedProbeWindow
	// （800ms/2s），与出口测速**逐字一致**。判据要拿这两个数相比，
	// 窗口不同就是在比两种口径的量 —— 真机 0.2.221 的 634KB/s vs 172KB/s
	// 正是这样被误判成 forward_slow 的。
	for i, target := range tunnelProbeTargets {
		budget := 13 * time.Second
		if i > 0 {
			budget = 10 * time.Second
		}
		bps, why := systemTunnelBpsVia(ctx, target.host, target.path, streams, budget)
		if bps > 0 {
			return bps, ""
		}
		if why != "" {
			lastWhy = target.host + " → " + why
		}
		if err := ctx.Err(); err != nil {
			return 0, "整体超时：" + lastWhy
		}
	}
	if lastWhy == "" {
		lastWhy = "所有测速目标都没拿到字节（没有具体错误）"
	}
	// 把「DNS 超时」单独标出来（0.2.172）。
	//
	// 0.2.171 真机那行原文是：
	//
	//	隧道测速失败原因：cachefly.cachefly.net → 没有收到数据（连接: dial tcp: lookup cachefly.cachefly.net: i/o timeout）
	//
	// `lookup … i/o timeout` 是**宿主栈域名解析超时**，和「IP 通不通」「隧道转不转发」
	// 完全是三件事。它同时意味着所有「用域名」的功能都坏（预注册、应用内的域名），
	// 而不只是测速。原样带出去会被读成又一次「链路慢」。
	if strings.Contains(lastWhy, "lookup ") || strings.Contains(lastWhy, "no such host") ||
		strings.Contains(lastWhy, "i/o timeout") {
		lastWhy += "（DNS：宿主栈解析域名超时 —— 这条坏了时所有「用域名」的功能都会失败，" +
			"不只是测速；先用 1.1.1.1:443 这类字面 IP 验证隧道是否在转发）"
	}
	return 0, lastWhy
}

func measureSystemTunnelBps(ctx context.Context, streams int) int64 {
	bps, _ := measureSystemTunnelBpsWithReason(ctx, streams)
	return bps
}

// systemTunnelBpsVia 用指定目标量一次，测不到返回 (0, 原因)。
func systemTunnelBpsVia(ctx context.Context, host, path string, streams int, budget time.Duration) (int64, string) {
	// 只有 speed.cloudflare.com 有「已验证的字面 IP」这条快路；其它目标必须走 DNS。
	ip := ""
	if host == probeSpeedHost {
		ip = lookupProbeSpeedIP()
	}
	open := func(d context.Context) (net.Conn, error) {
		addr := net.JoinHostPort(host, "443")
		if ip != "" {
			addr = net.JoinHostPort(ip, "443")
		}
		// 普通 net.Dialer：**故意不 protect** —— 我们要的就是「宿主栈被系统路由
		// 进 tun」这条路，也就是用户浏览器走的那条。用隧道自己的 socket 测出来的
		// 是这个进程的数据面，不是用户的。
		dl := &net.Dialer{Timeout: 3 * time.Second}
		return dl.DialContext(d, "tcp", addr)
	}
	dctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// 用带 path 的那一版：不同源的大文件路径不一样（`/__down?bytes=`、
	// `/files/10Mb.dat`、`/10mb.test`），复用 speedProbeVia 会一律去要
	// `/__down?bytes=...`，proof.ovh 和 cachefly 上就是 404。
	//
	// 预热/采样窗口与出口测速（MeasureViaLocalSocks）**同源**（0.2.222）：
	// 两边都读 SelfcheckProbeWindows()，谁改了都是两边一起变。
	warmup, window := SelfcheckProbeWindows()
	return speedProbePathViaTO(dctx, open, host, path, streams,
		warmup, window, speedProbeConnectTO)
}

// ProbeSystemTunnelBpsWithReason 是 measureSystemTunnelBpsWithReason 的导出壳（0.2.171）。
func ProbeSystemTunnelBpsWithReason(ctx context.Context, streams int) (int64, string) {
	return measureSystemTunnelBpsWithReason(ctx, streams)
}

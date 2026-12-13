package engine

// 预热探针目标的**结构性**约束（0.2.150）。
//
// 背景（真机 2026-12-11 19:0x，0.2.149）：
//
//	[warp] warp-base failed to get the second response from http://1.1.1.1/:
//	       Head "http://1.1.1.1/": context deadline exceeded
//	[engine] OpenVPN 出口：中继 … 握手成功但数据不通（cdn-cgi/trace: EOF；
//	         ip-api: HTTP 502；ipinfo.io: EOF），继续等其它候选
//
// 实测（同一台手机的物理网络）：Cloudflare 的 1.1.1.1 在 80 端口对 `/`、
// `/cdn-cgi/trace`、`/generate_204` **任何路径**都回 301 → https://1.1.1.1/。
// 探针跟随跳转后要再连 443；中继不放行 443 到 1.1.1.1 时，健康的中继会因
// 「目标自己跳转」被判死。这就是本文件守的东西。

import (
	"net"
	"net/url"
	"strings"
	"testing"
)

// TestEgressProbeURLsAreLiteralAndNoRedirect 守住三条不变量：
// ① 每个目标都必须是字面 IP（域名要先经出口解析，出口没起来时是死结）；
// ② 首选必须是 HTTPS（HTTP 到 1.1.1.1 一定 301，多一跳就多一次误判）；
// ③ 轮换表不能退化成只有老目标。
func TestEgressProbeURLsAreLiteralAndNoRedirect(t *testing.T) {
	if len(egressProbeURLs) < 2 {
		t.Fatalf("探针目标至少要有一个备选（单一目标被链路掐死时整窗误判）：%v", egressProbeURLs)
	}
	first := egressProbeURLs[0]
	if !strings.HasPrefix(first, "https://") {
		t.Errorf("首选探针必须是 HTTPS，实际 %q", first)
	}
	for _, raw := range egressProbeURLs {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("探针目标 %q 解析失败：%v", raw, err)
		}
		host := u.Hostname()
		if host == "" {
			t.Fatalf("探针目标 %q 没有 host", raw)
		}
		for _, r := range host {
			if !(r >= '0' && r <= '9') && r != '.' && r != ':' {
				t.Fatalf("探针 host 必须是字面 IP（不能要 DNS），实际 %q（完整：%s）", host, raw)
			}
		}
	}
}

// TestEgressProbeURLRotates 确认轮换真的在轮换：连续几次尝试必须取到不同的目标。
//
// 这条用例防的是「把轮换写成永远取 egressProbeURLs[0]」——那样 HTTPS 目标一旦
// 被某个中继掐死，整窗还是全灭，等于没改。
func TestEgressProbeURLRotates(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < len(egressProbeURLs); i++ {
		seen[egressProbeURL(i)] = true
	}
	if len(seen) != len(egressProbeURLs) {
		t.Fatalf("前 %d 次尝试只用到 %d 个不同目标：%v",
			len(egressProbeURLs), len(seen), egressProbeURLs)
	}
	// 回绕：第 len 次必须回到第一个。
	if got, want := egressProbeURL(len(egressProbeURLs)), egressProbeURL(0); got != want {
		t.Fatalf("轮换没有回绕：第 %d 次=%q，第 0 次=%q", len(egressProbeURLs), got, want)
	}
	// 负数/越界不能 panic（tries 是局部计数器，未来被改错时要在这里红）。
	if egressProbeURL(-1) == "" {
		t.Fatalf("负数尝试不该返回空目标")
	}
}

// TestEgressProbeURLsSpanMultipleASN 是 0.2.168 的**行为合同**。
//
// 真机 0.2.167 连续三轮、每轮三个中继同时全灭，而证据是：
//
//	[front] 前置心跳 2/2 通，内核自报重握手 0 次        ← 前置没问题
//	[OpenVPN](openvpn-exit) handshake complete          ← 中继握手也成了
//	中继 … 未能起来（20s 内没能开始转发: Timeout → https://1.1.1.1/）
//
// 三个探针目标（trace / https://1.1.1.1/ / http://1.1.1.1/）**是同一台服务器**。
// 节点只要拦掉 1.1.1.1，健康中继就被一起判死 —— 这是 VPN Gate 家宽节点的常态
// 策略（家长控制 / 运营商 QoS / 本地 DNS 劫持），不是罕见情况。
//
// 更关键的是**窗口根本轮不到第三个目标**：满窗 20s = 15s + 7s，只跑两次；
// 短窗 8s 只跑一次。所以「换 ASN」必须出现在前两位，否则写了也等于没写。
func TestEgressProbeURLsSpanMultipleASN(t *testing.T) {
	// 前两个目标必须是不同 /8 —— 否则窗口只够跑两次时，等于还是一个 ASN 单点。
	first := egressProbeURLs[0]
	second := egressProbeURLs[1]

	h1 := probeHostOf(t, first)
	h2 := probeHostOf(t, second)
	if h1[:strings.IndexByte(h1, '.')] == h2[:strings.IndexByte(h2, '.')] {
		t.Fatalf("前两个探针目标落在同一个 /8（%s 与 %s）："+
			"满窗只够跑两次、短窗只够跑一次，换 ASN 写在第三个位置等于没写", h1, h2)
	}

	// 整张表至少要覆盖 3 个不同 /8，才谈得上「抗单点封锁」。
	slash8 := map[string]bool{}
	for _, raw := range egressProbeURLs {
		h := probeHostOf(t, raw)
		slash8[h[:strings.IndexByte(h, '.')]] = true
	}
	if len(slash8) < 3 {
		t.Fatalf("探针只覆盖 %d 个 /8（%v）：单一服务商被拦时整批中继会一起误判",
			len(slash8), slash8)
	}
}

// TestEgressProbeURLSecondIsNotCloudflare 明确钉住：第二个目标不能再是 1.1.1.1 段。
//
// 留着这条是因为它太容易回退 —— 只要有人「顺手」把 https://1.1.1.1/ 挪回第二位，
// 满窗两次尝试就又全压在 Cloudflare 上了，而这正是 0.2.167 连挂三轮的原因。
func TestEgressProbeURLSecondIsNotCloudflare(t *testing.T) {
	if strings.Contains(egressProbeURL(1), "1.1.1.1") {
		t.Fatalf("第 2 次探测又回到了 1.1.1.1（%q）：满窗只够跑两次，这会退回 0.2.167 的全灭", egressProbeURL(1))
	}
}

// probeHostOf 取探针目标的字面 IP，顺便断言它真的是 IP（不是域名）。
func probeHostOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("探针目标 %q 解析失败：%v", raw, err)
	}
	host := u.Hostname()
	if host == "" {
		t.Fatalf("探针目标 %q 没有 host", raw)
	}
	if net.ParseIP(host) == nil {
		t.Fatalf("探针 host 必须是字面 IP，实际 %q", host)
	}
	return host
}

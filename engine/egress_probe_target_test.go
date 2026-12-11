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

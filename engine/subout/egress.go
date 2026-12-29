package subout

// 订阅出口的「出口信息」查询。
//
// 为什么必须单独做：订阅出口的数据面由 mihomo 接管，不经过 Engine.Connect，
// 所以引擎拿不到普通连接那套 /meta 探测结果。以前连上之后 ExitIP 一直是空串，
// 首页就永远显示「获取中…」，而显示的「国家」还只是用户在设置里选的国家码。
//
// 这里经内核的 mixed-port（HTTP 代理）真查一次，把出口 IP、属地、运营商/AS、
// 线路类型（机房 / 家宽 / 商网 / 共享代理）一起带回来。DNS 由内核解析，
// 不会走宿主栈，也就不会被 VpnService 的 dns-hijack 绕回去。

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// EgressInfo 是一次出口信息查询的结果。字段都是字符串，方便引擎直接写进快照。
type EgressInfo struct {
	IP      string
	Country string
	Org     string
	Kind    string
	Colo    string
}

type ipAPIEgress struct {
	Status      string `json:"status"`
	Message     string `json:"message"`
	Query       string `json:"query"`
	CountryCode string `json:"countryCode"`
	ISP         string `json:"isp"`
	Org         string `json:"org"`
	AS          string `json:"as"`
	Hosting     bool   `json:"hosting"`
	Proxy       bool   `json:"proxy"`
	Mobile      bool   `json:"mobile"`
}

type ipInfoEgress struct {
	IP      string `json:"ip"`
	Country string `json:"country"`
	Org     string `json:"org"`
	City    string `json:"city"`
}

// CheckProxyAlive 经订阅内核本地 mixed-port 发一次极轻量的 204 探活请求，
// 替代每 8 秒三路并发 geo-IP 查询（防止高频外部 API 风暴/429 限流）。
func CheckProxyAlive(proxyPort int, timeout time.Duration) (string, bool) {
	if proxyPort <= 0 {
		return "", false
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", proxyPort))
	cli := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			DisableKeepAlives: true,
		},
	}
	for _, u := range []string{
		"http://cp.cloudflare.com/generate_204",
		"http://www.gstatic.com/generate_204",
	} {
		resp, err := cli.Get(u)
		if err != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
			return "ok", true
		}
	}
	return "", false
}

// TraceInfo 是「经出口取一次 Cloudflare trace」的结果（0.2.150）。
//
// 与 EgressInfo 的分工很清楚：
//
//	EgressInfo 要运营商 / 线路类型（家宽还是机房），必须解析 ip-api.com 这类域名；
//	TraceInfo  只回答两件事 —— 字节能双向流动吗、出口是哪个 IP。
//
// 所以它的目标固定是**字面 IP**（https://1.1.1.1/cdn-cgi/trace），全程不碰 DNS。
// 出口刚握完手、DNS 还没热的那一刻，域名解析本身就可能失败，用域名探针会把
// 「通」误判成「不通」—— 真机 2026-12-11 19:0x 就是这么把几个已经能转发的中继
// 一个个否掉的（`cdn-cgi/trace: EOF；ip-api: HTTP 502；ipinfo.io: EOF`）。
type TraceInfo struct {
	IP      string // ip=
	Country string // loc=
	Colo    string // colo=
	// Warp=on 表示这趟流量是从 Cloudflare WARP 网络出去的。
	// 出口本该是中继（VPN Gate），却报 warp=on，就说明流量回退到了前置 WARP。
	Warp string // warp=
}

// TraceURLByIP 是 trace 探针的目标：字面 IP、HTTPS、永不跳转。
//
// 为什么不是 http://1.1.1.1/（0.2.149 及之前用的就是它，2026-12-11 实测）：
// Cloudflare 在 80 端口对**任何路径**（`/`、`/cdn-cgi/trace`、`/generate_204`）
// 一律回 301 → `https://1.1.1.1/`。探测端跟随跳转后要再连 443，中继一旦不放行
// 443 到 1.1.1.1，就稳定复现
//
//	warp-base failed to get the second response from http://1.1.1.1/:
//	Head "http://1.1.1.1/": context deadline exceeded
//
// —— 一个健康的中继被「目标自己跳转」判死。HTTPS + /cdn-cgi/trace 一次握手
// 一个 200，没有第二跳，判定就干净了。
const TraceURLByIP = "https://1.1.1.1/cdn-cgi/trace"

// FetchTraceViaIP 经 proxyPort 取一次 trace；proxyPort<=0 表示走宿主栈。
func FetchTraceViaIP(proxyPort int, timeout time.Duration) (TraceInfo, error) {
	return FetchTraceViaIPContext(context.Background(), proxyPort, timeout)
}

func FetchTraceViaIPContext(ctx context.Context, proxyPort int, timeout time.Duration) (TraceInfo, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	tr := &http.Transport{
		DisableKeepAlives: true,
		// 这里判的是「字节能来回」，不是「证书可信」。目标固定是 Cloudflare
		// 自己的 anycast IP，出口链路做 TLS 中间人时该由出口策略处理，
		// 不该让一个连通性探针因为证书链问题误判「不通」。
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	if proxyPort > 0 {
		proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", proxyPort))
		tr.Proxy = http.ProxyURL(proxyURL)
	}
	cli := &http.Client{Timeout: timeout, Transport: tr}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, TraceURLByIP, nil)
	if err != nil {
		return TraceInfo{}, err
	}
	resp, err := cli.Do(req)
	if err != nil {
		return TraceInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return TraceInfo{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return TraceInfo{}, err
	}
	info := ParseTrace(string(body))
	if info.IP == "" {
		return TraceInfo{}, errors.New("trace 响应里没有 ip=")
	}
	return info, nil
}

// ParseTrace 解析 cdn-cgi/trace 的 key=value 文本。
//
// 单独拆出来是为了可测：这份文本的格式（每行一个 key=value、末尾空行）属于
// 外部约定，坏掉时应该由测试报警，而不是等到真机上「出口 IP 又变空了」。
func ParseTrace(body string) TraceInfo {
	var t TraceInfo
	for _, line := range strings.Split(body, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "ip":
			t.IP = v
		case "loc":
			t.Country = v
		case "colo":
			t.Colo = v
		case "warp":
			t.Warp = v
		}
	}
	return t
}

// FetchEgressInfo queries the real exit.
//
// proxyPort > 0 routes every request through the subscription kernel's
// loopback mixed-port; 0 uses the host stack instead — while a system VPN is
// up that stack is the tunnel itself, so the same probe also works for
// WARP / Psiphon / OpenVPN exits (they only lack the org/kind fields).
func FetchEgressInfo(proxyPort int, timeout time.Duration) (EgressInfo, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	tr := &http.Transport{DisableKeepAlives: true}
	if proxyPort > 0 {
		proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", proxyPort))
		tr.Proxy = http.ProxyURL(proxyURL)
	}
	cli := &http.Client{Timeout: timeout, Transport: tr}

	var (
		info EgressInfo
		mu   sync.Mutex
		wg   sync.WaitGroup
		errs []string
	)
	record := func(fn func(*EgressInfo)) {
		mu.Lock()
		fn(&info)
		mu.Unlock()
	}
	fail := func(what string, err error) {
		mu.Lock()
		errs = append(errs, fmt.Sprintf("%s: %v", what, err))
		mu.Unlock()
	}
	get := func(rawURL string) ([]byte, error) {
		resp, err := cli.Get(rawURL)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	}

	// 并发三路：Cloudflare trace 给 IP/属地/边缘，ip-api 给运营商与线路类型，
	// ipinfo.io 是前两个被拦时的兜底。任何一路成功都够把「获取中…」变成结果。
	wg.Add(3)

	// 1) /cdn-cgi/trace：纯文本，最不容易被拦。
	go func() {
		defer wg.Done()
		body, err := get("https://www.cloudflare.com/cdn-cgi/trace")
		if err != nil {
			fail("cdn-cgi/trace", err)
			return
		}
		var ip, loc, colo string
		for _, line := range strings.Split(string(body), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok {
				continue
			}
			switch k {
			case "ip":
				ip = v
			case "loc":
				loc = v
			case "colo":
				colo = v
			}
		}
		if ip == "" {
			fail("cdn-cgi/trace", errors.New("响应里没有 ip="))
			return
		}
		record(func(o *EgressInfo) {
			o.IP = ip
			if loc != "" {
				o.Country = loc
			}
			o.Colo = colo
		})
	}()

	// 2) ip-api：机房/家宽/商网/共享代理的判定都靠它。
	go func() {
		defer wg.Done()
		body, err := get("http://ip-api.com/json/?fields=status,message,query,country,countryCode,isp,org,as,hosting,proxy,mobile")
		if err != nil {
			fail("ip-api", err)
			return
		}
		var r ipAPIEgress
		if err := json.Unmarshal(body, &r); err != nil {
			fail("ip-api", err)
			return
		}
		if r.Status != "success" {
			fail("ip-api", errors.New(r.Message))
			return
		}
		org := r.Org
		if org == "" {
			org = r.ISP
		}
		if r.AS != "" {
			org = strings.TrimSpace(org + " · " + r.AS)
		}
		record(func(o *EgressInfo) {
			if o.IP == "" {
				o.IP = r.Query
			}
			if o.Country == "" {
				o.Country = r.CountryCode
			}
			o.Org = org
			o.Kind = classifyEgressKind(r)
		})
	}()

	// 3) ipinfo.io：免费、HTTPS，前两路被节点拦时至少能拿到 IP 和属地。
	go func() {
		defer wg.Done()
		body, err := get("https://ipinfo.io/json")
		if err != nil {
			fail("ipinfo.io", err)
			return
		}
		var r ipInfoEgress
		if err := json.Unmarshal(body, &r); err != nil {
			fail("ipinfo.io", err)
			return
		}
		if r.IP == "" {
			fail("ipinfo.io", errors.New("响应里没有 ip"))
			return
		}
		record(func(o *EgressInfo) {
			if o.IP == "" {
				o.IP = r.IP
			}
			if o.Country == "" {
				o.Country = r.Country
			}
			if o.Org == "" {
				o.Org = r.Org
			}
		})
	}()

	wg.Wait()
	if info.IP == "" {
		if len(errs) > 0 {
			return EgressInfo{}, errors.New(strings.Join(errs, "；"))
		}
		return EgressInfo{}, errors.New("三个出口信息源都没返回 IP")
	}
	if info.Kind == "" {
		info.Kind = "未知"
	}
	return info, nil
}

// classifyEgressKind 把 ip-api 的字段翻译成界面上的线路类型。
//
// 「机房」优先：hosting=true 的 IP 就算 AS 里写着某家电信，也是托管机房。
// 家宽按常见住宅 ISP 关键词识别；其余有运营商/AS 的一律算商网（企业专线 /
// 商业宽带），这比笼统写「未知」更能解释为什么 IP 属地和节点国家不一致。
func classifyEgressKind(r ipAPIEgress) string {
	switch {
	case r.Hosting:
		return "机房"
	case r.Proxy:
		return "共享代理"
	case r.Mobile:
		return "移动网络"
	}
	hay := strings.ToLower(r.ISP + " " + r.Org + " " + r.AS)
	for _, kw := range []string{
		"comcast", "charter", "spectrum", "verizon", "at&t", "bt ", "vodafone",
		"softbank", "kddi", "ntt", "docomo", "au ", "telecom", "unicom", "mobile",
		"chinanet", "telus", "rogers", "telstra", "optus", "sk broadband", "kt ",
		"deutsche telekom", "orange", "telefonica", "telecom italia",
	} {
		if strings.Contains(hay, kw) {
			return "家宽"
		}
	}
	if r.ISP != "" || r.AS != "" {
		return "商网"
	}
	return "未知"
}

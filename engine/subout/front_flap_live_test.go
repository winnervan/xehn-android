package subout

// 前置 WARP 出站的**实网复现台**（0.2.159）。
//
// 为什么要有它：真机上「前置握手成功 → keepalive 有去无回 → 每 15 秒重握手 →
// 三个中继 32 秒预热窗口全 Timeout」这条故障，每验证一次要等一轮 CI 构建 + 用户
// 装包 + 手工复现，代价太高（0.2.150–0.2.158 已经这么烧了九轮）。而这条链路里
// **唯一不依赖手机的部分**恰好就是坏的那一段 —— `warp-base` 这条 mihomo 原生
// wireguard 出站：不需要系统 tun、不需要 openvpn 中继，只要一段能把包发到
// Cloudflare 的网络。
//
// 所以这里把「前置」单独拎出来跑：注册一台设备 → 渲染只含 warp-base 的最小配置 →
// 起内核 → 按变体（MTU / keepalive / 混淆参数 / 是否复跑同一把钥匙）各观察 45 秒，
// 每 5 秒用内核自己的 REST 接口敲一次 `https://1.1.1.1/cdn-cgi/trace`。
//
// 判读：
//
//	所有变体都 10/10 通 → 干净网络下前置稳定，真机抖动来自路径/DPI/账号侧，
//	                        下一刀该往混淆与 MTU 走；
//	某个变体开始失败、且日志里出现 `stopped hearing back` → 复现成功，可以直接在
//	                        CI 里 A/B 参数，不用再麻烦用户；
//	只有「复跑」变体失败 → 就是「同一把钥匙两条会话被 Cloudflare 互踢」，
//	                        0.2.158 的专用账号是必需项而不是锦上添花。
//
// 默认跳过，跑法：
//
//	XEHN_LIVE_FRONT=1 go test ./subout/ -run TestLiveFrontFlap -v -timeout 11m
//
// 会现注册两台 WARP 设备（主账号 + 前置专用账号，写进临时目录）。

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/warp"
)

// frontFlapTexts 是「内核自报前置断了」的原话（与 engine/front_watch.go 保持逐字一致）。
var frontFlapTexts = []string{
	"Retrying handshake because we stopped hearing back",
	"Handshake did not complete after",
}

func frontFlapText(line string) bool {
	for _, m := range frontFlapTexts {
		if strings.Contains(line, m) {
			return true
		}
	}
	return false
}

// frontVariant 是一组待比较的前置参数。
type frontVariant struct {
	name      string
	mtu       int
	keepalive int
	awg       bool // 是否渲染 amnezia-wg-option（jc/jmin/jmax[/i1]）
	i1        bool // 是否带上 i1 伪装包（仅 awg 变体有意义）
	seconds   int
}

// frontResult 是一个变体的实测结果。
type frontResult struct {
	name       string
	probes     int
	ok         int
	firstFailS int // 第几秒出现第一次失败；-1 = 全程通
	flaps      int // 内核自报重握手次数
	handshakes int // 内核自报收到握手回应次数
	err        string
}

// String 让结果能一行打印，CI 日志里好 grep。
func (r frontResult) String() string {
	return fmt.Sprintf("variant=%-16s probes=%d ok=%d first_fail=%ds flaps=%d handshakes=%d%s",
		r.name, r.probes, r.ok, r.firstFailS, r.flaps, r.handshakes,
		func() string {
			if r.err == "" {
				return ""
			}
			return " err=" + r.err
		}())
}

// frontTestPort 要一个空闲的回环端口给 external-controller 用。
func frontTestPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("拿不到空闲端口：%v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// frontYAML 渲染「只有 warp-base 一条出站」的最小配置。
//
// 刻意不写 mixed-port / tun：这份配置唯一要做的事就是让内核去拨那条 wireguard。
func frontYAML(p warp.WARPBaseParams, apiPort, keepalive int, awg, withI1 bool) (string, error) {
	host, port, err := net.SplitHostPort(p.Endpoint)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "mode: rule\nlog-level: debug\nexternal-controller: 127.0.0.1:%d\n", apiPort)
	b.WriteString("proxies:\n")
	fmt.Fprintf(&b, "  - name: %s\n    type: wireguard\n", warpBaseName)
	fmt.Fprintf(&b, "    private-key: %s\n", p.PrivateKey)
	if p.Address4 != "" {
		fmt.Fprintf(&b, "    ip: %s\n", p.Address4)
	}
	if p.Address6 != "" {
		fmt.Fprintf(&b, "    ipv6: %s\n", p.Address6)
	}
	fmt.Fprintf(&b, "    mtu: %d\n    persistent-keepalive: %d\n    udp: true\n", p.MTU, keepalive)
	fmt.Fprintf(&b, "    peers:\n      - server: %s\n        port: %s\n", host, port)
	fmt.Fprintf(&b, "        public-key: %s\n", p.PeerPublicKey)
	b.WriteString("        allowed-ips: ['0.0.0.0/0', '::/0']\n")
	if awg && p.Jc > 0 {
		fmt.Fprintf(&b, "    amnezia-wg-option: {jc: %d, jmin: %d, jmax: %d", p.Jc, p.Jmin, p.Jmax)
		if withI1 && p.I1 != "" {
			fmt.Fprintf(&b, ", i1: '%s'", p.I1)
		}
		b.WriteString("}\n")
	}
	fmt.Fprintf(&b, "rules:\n  - MATCH,%s\n", warpBaseName)
	return b.String(), nil
}

// runFrontVariant 起内核、观察一段时间、关掉，返回结果。
func runFrontVariant(t *testing.T, endpoint string, v frontVariant) frontResult {
	t.Helper()
	res := frontResult{name: v.name, firstFailS: -1}

	params, ok := warp.BuildWARPBaseParams("awg", endpoint, v.mtu)
	if !ok {
		res.err = "BuildWARPBaseParams 失败（账号没准备好？）"
		return res
	}
	apiPort := frontTestPort(t)
	yamlText, err := frontYAML(params, apiPort, v.keepalive, v.awg, v.i1)
	if err != nil {
		res.err = "渲染配置失败: " + err.Error()
		return res
	}

	// 内核日志是**另一个 goroutine** 送进来的，计数走锁，取快照也在锁里。
	var (
		mu    sync.Mutex
		flaps int
		hs    int
	)
	snapshot := func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return flaps, hs
	}
	SetLogf(func(s string) {
		mu.Lock()
		if frontFlapText(s) {
			flaps++
		}
		if strings.Contains(s, "Received handshake response") {
			hs++
		}
		mu.Unlock()
		t.Logf("[内核] %s", s)
	})

	Stop()
	NewAttempt()
	if err := Start(yamlText); err != nil {
		res.err = "内核启动失败: " + err.Error()
		return res
	}
	// 关内核放在快照**之后**：Shutdown 期间还会来几行，不能让它们写进已返回的结构。
	finish := func() frontResult {
		Stop()
		res.flaps, res.handshakes = snapshot()
		return res
	}

	// 控制器就绪（最多 10 秒；再慢说明内核本身没起来）。
	ready := false
	for i := 0; i < 20; i++ {
		if ProbeController(apiPort) == nil {
			ready = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !ready {
		res.err = "内核 REST 控制器 10s 内未就绪"
		return finish()
	}

	start := time.Now()
	next := start
	for {
		if time.Since(start) >= time.Duration(v.seconds)*time.Second {
			return finish()
		}
		if now := time.Now(); now.Before(next) {
			time.Sleep(next.Sub(now))
		}
		next = next.Add(5 * time.Second)

		msg, ms, perr := ProbeProxyDelay(apiPort, warpBaseName, TraceURLByIP, frontProbeTimeoutMsForTest)
		res.probes++
		if perr == nil && ms > 0 {
			res.ok++
			t.Logf("[%s] +%ds 通：%d ms", v.name, int(time.Since(start).Seconds()), ms)
			continue
		}
		if res.firstFailS < 0 {
			res.firstFailS = int(time.Since(start).Seconds())
		}
		if msg == "" && perr != nil {
			msg = perr.Error()
		}
		t.Logf("[%s] +%ds 失败：%s", v.name, int(time.Since(start).Seconds()), msg)
	}
}

// frontProbeTimeoutMsForTest 与交接后首次验证同一个预算（2.5 秒）。
const frontProbeTimeoutMsForTest = 2500

// TestLiveFrontFlap 是上面那段说明的实现。
func TestLiveFrontFlap(t *testing.T) {
	if os.Getenv("XEHN_LIVE_FRONT") == "" {
		t.Skip("设置 XEHN_LIVE_FRONT=1 才跑（会注册 WARP 设备并占用约 5 分钟）")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	report := func(s string) { t.Logf("[live] %s", s) }

	if _, err := warp.LoadOrRegisterAccount(ctx, filepath.Join(dir, "acct.json"), "", report); err != nil {
		t.Skipf("主账号注册失败（这台机器到不了 Cloudflare？）：%v", err)
	}
	if err := warp.EnsureFrontAccount(ctx, dir, report); err != nil {
		report(fmt.Sprintf("前置专用账号注册失败，本轮回落主账号：%v", err))
	}
	report(fmt.Sprintf("前置专用账号就绪=%v", warp.FrontAccountReady()))

	endpoints := []string{"8.6.112.88:2408", "162.159.192.1:2408", "188.114.96.1:2408"}
	warm := frontVariant{name: "warmup", mtu: 1280, keepalive: 10, awg: true, i1: true, seconds: 10}
	endpoint := ""
	for _, ep := range endpoints {
		r := runFrontVariant(t, ep, warm)
		t.Logf("端点探测 %s：%s", ep, r)
		if r.ok > 0 {
			endpoint = ep
			break
		}
	}
	if endpoint == "" {
		t.Skipf("三个端点都没能在 10 秒内转发字节，这台机器复现不出这条链路（不是回归）")
	}
	report("选定端点：" + endpoint)

	// 变体顺序有意义：前两个**用同一把钥匙连两次**，专门检验「服务端旧会话残留
	// 会不会踢掉新会话」；后面几个才是参数 A/B。
	variants := []frontVariant{
		{name: "awg-1280-ka10", mtu: 1280, keepalive: 10, awg: true, i1: true, seconds: 45},
		{name: "awg-1280-ka10-复跑", mtu: 1280, keepalive: 10, awg: true, i1: true, seconds: 45},
		{name: "awg-1240-ka10", mtu: 1240, keepalive: 10, awg: true, i1: true, seconds: 45},
		{name: "awg-1280-无i1", mtu: 1280, keepalive: 10, awg: true, i1: false, seconds: 45},
		{name: "wg-1280-ka10", mtu: 1280, keepalive: 10, awg: false, i1: false, seconds: 45},
	}
	var results []frontResult
	for _, v := range variants {
		r := runFrontVariant(t, endpoint, v)
		results = append(results, r)
		t.Logf("结果：%s", r)
	}
	// 表格汇总（真机上肉眼扫一遍就知道哪个参数有用）。
	for _, r := range results {
		t.Logf("%-22s 通 %d/%d 首败 %ds 重握手 %d 握手回应 %d %s",
			r.name, r.ok, r.probes, r.firstFailS, r.flaps, r.handshakes, r.err)
	}
	t.Logf("FRONT-LIVE endpoint=%s %s", endpoint, strings.Join(func() []string {
		out := make([]string, 0, len(results))
		for _, r := range results {
			out = append(out, r.String())
		}
		return out
	}(), " | "))
}

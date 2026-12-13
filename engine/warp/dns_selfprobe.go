package warp

// DNS 自诊（0.2.176）。
//
// 为什么需要这一件东西：0.2.171 起 `[selfcheck]` 会说出「测速失败原因」，
// 0.2.172 又给原因加了「DNS：宿主栈解析域名超时」的后缀。可是**为什么超时**
// 始终没有证据，因为唯一能回答这个问题的行
//
//	[mihomo] [UDP] 198.18.0.1:13836 --> 198.18.0.2:53 match Match using 订阅出口
//
// 是 mihomo 的明细行，被 `VpnLog` 的「已省略 N 行 mihomo 明细（DNS/规则/超时连接）」
// 过滤掉了 —— 0.2.175 就是在这种「判据看不见」的状态下发版、再等一轮真机。
//
// 这一版自己发查询，把结论压成一行 `[selfcheck]`（走免限流通道）：
//
//	[selfcheck] DNS 自诊：198.18.0.2:53→fake-ip 198.19.0.7/3ms · 1.1.1.1:53→无应答 ·
//	          8.8.8.8:53→真实 172.66.0.218/180ms · 宿主栈→172.66.0.218
//
// 三种结果各自对应一种下一刀，不再需要猜：
//
//	① 198.18.0.2 → fake-ip      hijack 接住了，DNS 这条链是好的
//	② 198.18.0.2 → 真实 IP      hijack 接住了但没走 fake-ip（中间件/配置问题）
//	③ 198.18.0.2 → 无应答        hijack 没接住（0.2.175 无效），包被当普通 UDP 转了
//	④ 三个都无应答 + 宿主栈正常  宿主栈没走 tun DNS（Kotlin 侧 addDnsServer/排除自身）
//	⑤ 内核 fake-ip 正常而宿主栈拿到真实 IP → 宿主栈绕过了内核 DNS
//
// 全程只用宿主栈的普通 UDP socket（**故意不 protect**）：要量的正是
// 「Android 自己的解析器走系统 tun 这条路」，protect 之后量到的是物理网卡，
// 那就不是我们要诊断的东西了。

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

// fakeIPPrefix 是内核 `dns.fake-ip-range = 198.19.0.1/16` 的前缀。
//
// 不引 subout 包（它 import 本包），所以这里用字面前缀；两边由
// `TestDNSProbeFakeRangeMatchesSubout` 之外的真机日志互相印证 —— 只要日志里
// 出现过 `198.19.x.x` 就说明前缀没写错，写错的表现是「fake-ip 判成真实 IP」，
// 一眼能看出来。
const fakeIPPrefix = "198.19."

// DNSProbeName 是自诊用的查询名。**刻意选真机里真正失败过的名字**：
// `speed.cloudflare.com` 在 0.2.175 报的是 `No address associated with hostname`，
// `proof.ovh.net` 报的是 `lookup … i/o timeout`。用 example.com 这种名字会让
// 「内核 fake-ip 有没有命中」这件事失去可比性。
const DNSProbeName = "speed.cloudflare.com"

// DNSProbe 是一次 A 查询的结果。
type DNSProbe struct {
	Server string        // "ip:53"
	Name   string        // 查询名
	RCode  int           // 0=NOERROR；非 0 见 rcodeName
	IPs    []string      // A 记录（可能为空）
	Took   time.Duration // 从发出到收到应答
	Err    string        // 非空表示没拿到应答（超时 / 网络错误 / 报文坏）
}

// Fake 表示应答里至少有一个地址落在 fake-ip 段 —— 也就是内核自己答的。
func (p DNSProbe) Fake() bool {
	for _, ip := range p.IPs {
		if strings.HasPrefix(ip, fakeIPPrefix) {
			return true
		}
	}
	return false
}

// String 把一次查询压成半句话，用于拼整行诊断。
func (p DNSProbe) String() string {
	switch {
	case p.Err != "":
		return p.Server + "→" + p.Err
	case p.RCode != 0:
		return p.Server + "→" + rcodeName(p.RCode)
	case len(p.IPs) == 0:
		// NOERROR 但一条 A 都没有：正是 Go 报 `No address associated with hostname`
		// 的那种应答（NODATA）。它和「超时」是两件事，必须分开写。
		return p.Server + "→空应答（0 条 A）"
	case p.Fake():
		return fmt.Sprintf("%s→fake-ip %s/%dms", p.Server, p.IPs[0], p.Took.Milliseconds())
	default:
		return fmt.Sprintf("%s→真实 %s/%dms", p.Server, p.IPs[0], p.Took.Milliseconds())
	}
}

func rcodeName(rc int) string {
	switch rc {
	case 1:
		return "FORMERR"
	case 2:
		return "SERVFAIL"
	case 3:
		return "NXDOMAIN"
	case 4:
		return "NOTIMP"
	case 5:
		return "REFUSED"
	default:
		return fmt.Sprintf("rcode=%d", rc)
	}
}

// buildDNSQuery 组一个最小的 A 查询（单问题、RD=1）。
//
// 手写而不是引 `golang.org/x/net/dns/dnsmessage`：引擎侧每多一个依赖，CI 就多
// 一份 module 下载风险，而这里要的只是「12 字节头 + 标签序列 + 4 字节问题尾」。
func buildDNSQuery(id uint16, name string) ([]byte, error) {
	trimmed := strings.TrimSuffix(name, ".")
	if trimmed == "" {
		return nil, fmt.Errorf("空查询名")
	}
	buf := make([]byte, 12, 12+len(trimmed)+6)
	binary.BigEndian.PutUint16(buf[0:], id)
	binary.BigEndian.PutUint16(buf[2:], 0x0100) // RD
	binary.BigEndian.PutUint16(buf[4:], 1)      // QDCOUNT
	for _, label := range strings.Split(trimmed, ".") {
		if label == "" || len(label) > 63 {
			return nil, fmt.Errorf("非法域名 %q", name)
		}
		buf = append(buf, byte(len(label)))
		buf = append(buf, label...)
	}
	buf = append(buf, 0)    // 名尾
	buf = append(buf, 0, 1) // QTYPE = A
	buf = append(buf, 0, 1) // QCLASS = IN
	return buf, nil
}

// skipDNSName 跳过一个域名，返回后继偏移。
//
// 压缩指针（0xC0 开头）按规范只有 2 字节、且指向别处，这里只跳不追 ——
// 我们只关心 A 记录的 rdata，不需要还原完整域名。
func skipDNSName(msg []byte, off int) (int, error) {
	for {
		if off >= len(msg) {
			return 0, fmt.Errorf("域名越界")
		}
		b := msg[off]
		switch {
		case b == 0:
			return off + 1, nil
		case b&0xc0 == 0xc0:
			if off+1 >= len(msg) {
				return 0, fmt.Errorf("压缩指针越界")
			}
			return off + 2, nil
		default:
			off += 1 + int(b)
		}
	}
}

// parseDNSResponse 取出 rcode 与所有 A 记录。
func parseDNSResponse(msg []byte) (rcode int, ips []string, err error) {
	if len(msg) < 12 {
		return 0, nil, fmt.Errorf("应答短于报文头")
	}
	rcode = int(msg[3] & 0x0f)
	qd := int(binary.BigEndian.Uint16(msg[4:6]))
	an := int(binary.BigEndian.Uint16(msg[6:8]))
	off := 12
	for i := 0; i < qd; i++ {
		off, err = skipDNSName(msg, off)
		if err != nil {
			return rcode, nil, err
		}
		if off+4 > len(msg) {
			return rcode, nil, fmt.Errorf("问题段被截断")
		}
		off += 4
	}
	for i := 0; i < an; i++ {
		off, err = skipDNSName(msg, off)
		if err != nil {
			return rcode, nil, err
		}
		if off+10 > len(msg) {
			return rcode, nil, fmt.Errorf("资源记录头被截断")
		}
		typ := binary.BigEndian.Uint16(msg[off:])
		rdlen := int(binary.BigEndian.Uint16(msg[off+8:]))
		off += 10
		if off+rdlen > len(msg) {
			return rcode, nil, fmt.Errorf("rdata 被截断")
		}
		if typ == 1 && rdlen == 4 {
			ips = append(ips, net.IPv4(msg[off], msg[off+1], msg[off+2], msg[off+3]).String())
		}
		off += rdlen
	}
	return rcode, ips, nil
}

// ProbeDNS 向 server（"ip:53"）发一条 A 查询并等应答。
//
// 用 `net.ListenPacket("udp", "")` 而不是 Dial：自己挑端口、自己校验事务 ID，
// 避免迟到的旧应答串到新查询上（真机里同一秒会有几十条同名查询）。
func ProbeDNS(ctx context.Context, server, name string, timeout time.Duration) DNSProbe {
	out := DNSProbe{Server: server, Name: name}
	if timeout <= 0 {
		timeout = 2500 * time.Millisecond
	}
	id := uint16(time.Now().UnixNano() & 0xffff)
	query, err := buildDNSQuery(id, name)
	if err != nil {
		out.Err = "组包失败"
		return out
	}
	conn, err := net.ListenPacket("udp", "")
	if err != nil {
		out.Err = "开 socket 失败"
		return out
	}
	defer conn.Close()
	addr, err := net.ResolveUDPAddr("udp", server)
	if err != nil {
		out.Err = "地址非法"
		return out
	}
	start := time.Now()
	deadline := start.Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	if _, err := conn.WriteTo(query, addr); err != nil {
		out.Err = "发送失败"
		return out
	}
	buf := make([]byte, 1500)
	for {
		n, from, err := conn.ReadFrom(buf)
		out.Took = time.Since(start)
		if err != nil {
			// 超时是最常见的一种，单独给词，别和别的错误混成一句「失败」。
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				out.Err = "无应答（超时）"
			} else {
				out.Err = "读取失败"
			}
			return out
		}
		if from.String() != addr.String() {
			continue // 不是我们问的那台
		}
		if n < 12 || binary.BigEndian.Uint16(buf[:2]) != id {
			continue // 事务 ID 不匹配：上一轮迟到的应答
		}
		rc, ips, perr := parseDNSResponse(buf[:n])
		out.RCode = rc
		out.IPs = ips
		if perr != nil {
			out.Err = "应答解析失败"
			out.IPs = nil
		}
		return out
	}
}

// ProbeDNSServers 并发问多台服务器（串行问三台会给自检多压 6 秒）。
func ProbeDNSServers(ctx context.Context, servers []string, name string, timeout time.Duration) []DNSProbe {
	out := make([]DNSProbe, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		wg.Add(1)
		go func(i int, srv string) {
			defer wg.Done()
			out[i] = ProbeDNS(ctx, srv, name, timeout)
		}(i, srv)
	}
	wg.Wait()
	return out
}

// HostStackResolve 用**宿主栈默认解析器**解析一次（Android 上是 getaddrinfo →
// netd → 系统 DNS），返回地址与失败原因。
//
// 这是「Go 的 `lookup … i/o timeout` 到底卡在哪一段」的对照项：
// 内核那三个地址若都答了 fake-ip，而这里拿不到地址，问题就在 Kotlin 侧
// （下发给应用的 DNS / 排除自身 / 主机路由），不在 mihomo。
func HostStackResolve(ctx context.Context, name string, timeout time.Duration) (ips []string, why string) {
	if timeout <= 0 {
		timeout = 4 * time.Second
	}
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(c, name)
	if err != nil {
		return nil, classifyResolveErr(err)
	}
	if len(addrs) == 0 {
		return nil, "空应答"
	}
	return addrs, ""
}

// classifyResolveErr 把解析错误压成短词（整段错误会撑爆 [selfcheck] 一行）。
func classifyResolveErr(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "No address associated"):
		return "无地址（NODATA/NXDOMAIN）"
	case strings.Contains(msg, "i/o timeout"), strings.Contains(msg, "deadline exceeded"):
		return "超时"
	case strings.Contains(msg, "server misbehaving"):
		return "服务器异常"
	case strings.Contains(msg, "connection refused"):
		return "被拒"
	default:
		return "解析失败"
	}
}

// FormatDNSDiagnosis 把「三台服务器 + 宿主栈」压成一行。
//
// 宿主栈那一项单独标 `宿主栈→`，因为它和最左边那台（198.18.0.2）本该给出同一个
// 答案：两边不一致就是「宿主栈没走 tun DNS」，一致就是「内核答错了」。
func FormatDNSDiagnosis(probes []DNSProbe, name string, hostIPs []string, hostWhy string) string {
	parts := make([]string, 0, len(probes)+1)
	for _, p := range probes {
		parts = append(parts, p.String())
	}
	switch {
	case hostWhy != "":
		parts = append(parts, "宿主栈→"+hostWhy)
	case len(hostIPs) > 0:
		parts = append(parts, "宿主栈→"+hostIPs[0])
	default:
		parts = append(parts, "宿主栈→未知")
	}
	return "查询 " + name + "：" + strings.Join(parts, " · ")
}

// DNSDiagnosisVerdict 把自诊结果压成**一句可执行的结论**（0.2.176）。
//
// 纯函数：入参就是日志里那几个值，方便单测把「观察到什么 → 该打哪一刀」钉死。
// 这一版只观测不改链路，所以判据必须足够细，细到下一版不用再猜。
func DNSDiagnosisVerdict(probes []DNSProbe, hostIPs []string, hostWhy string) string {
	var tunPeer *DNSProbe
	var anyReal bool
	for i := range probes {
		p := probes[i]
		if strings.HasPrefix(p.Server, tunSelfDNSPeer) {
			tunPeer = &probes[i]
		}
		if !p.Fake() && p.Err == "" && p.RCode == 0 && len(p.IPs) > 0 {
			anyReal = true
		}
	}
	hostOK := hostWhy == "" && len(hostIPs) > 0
	switch {
	case tunPeer == nil:
		return "自诊没拿到 tun 网内那一项（内部错误）"
	case tunPeer.Err != "":
		// 0.2.175 只加了 hijack 表项，如果包还进不来，这条一定命中。
		if hostOK {
			return "hijack 没接住 tun 网内 DNS（" + tunPeer.Server + " 无应答），但宿主栈能解析：" +
				"宿主栈走的是别的路，先修「包有没有进 tun」"
		}
		return "hijack 没接住 tun 网内 DNS（" + tunPeer.Server + " 无应答）：0.2.175 的 hijack 表项没生效，" +
			"查询被当普通 UDP 进出口，出口不放行 UDP:53"
	case !tunPeer.Fake():
		if tunPeer.RCode != 0 {
			return "hijack 接住了但内核答不出 A（" + rcodeName(tunPeer.RCode) + "）：查内核上游 / fake-ip-filter"
		}
		if len(tunPeer.IPs) == 0 {
			return "hijack 接住了但回了空应答（NODATA）：内核 DNS 侧没给 A，查 fake-ip 是否对整个域名生效"
		}
		return "hijack 接住了却返回真实 IP（" + tunPeer.IPs[0] + "）：fake-ip 没生效，查 enhanced-mode/fake-ip-filter"
	case !hostOK:
		return "内核已答 fake-ip 而宿主栈仍拿不到地址（" + hostWhy + "）：宿主栈没走 tun DNS，" +
			"问题在 Kotlin 侧（addDnsServer / 排除自身 / 主机路由），不在 mihomo"
	case anyReal:
		// tun 网内那台已经答了 fake-ip（上面两条没过），而公网那两台给的是真实 IP：
		// 说明宿主栈最终用的是公网 DNS —— 能用，但**没有经过 fake-ip**，
		// 于是「域名解析发生在出口侧」这个前提就不成立了，值得记一笔。
		return "tun 网内那台答 fake-ip，公网那两台给真实 IP：宿主栈可能没用 tun DNS（能通但没有 fake-ip 保护）"
	default:
		return "DNS 这条链正常（tun 网内那台已答 fake-ip，宿主栈也能解析）：不要把 tunnel=n/a 记在 DNS 账上"
	}
}

// tunSelfDNSPeer 是 tun 网内那台 DNS 的地址前缀（真机 0.2.174 抓到的目的地）。
//
// 和 subout 的 tunSelfDNS 是同一个事实，但两包不能互相 import（subout → warp），
// 所以这里只留前缀用于**判读**，不参与配置生成。
const tunSelfDNSPeer = "198.18.0.2"

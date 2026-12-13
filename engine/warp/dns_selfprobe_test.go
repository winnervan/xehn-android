package warp

// DNS 自诊的硬门禁用例（0.2.176）。
//
// 这一版只观测不改链路，所以用例守的是**判读**：观察到什么，结论必须是什么。
// 一旦有人改动 `formatDNSDiagnosis` / `DNSDiagnosisVerdict` 的措辞或分支，
// 真机日志的「判读」行就会变味，下一版又会回到猜。

import (
	"context"
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"
)

// TestDNSProbeQueryEncoding 守组包格式：写错一个字节，mihomo 的寻址就会把它
// 当别的查询，日志上表现为「无应答」，和「hijack 没接住」一模一样 —— 必须钉住。
func TestDNSProbeQueryEncoding(t *testing.T) {
	q, err := buildDNSQuery(0x1234, "speed.cloudflare.com")
	if err != nil {
		t.Fatalf("组包失败: %v", err)
	}
	if got := binary.BigEndian.Uint16(q[0:2]); got != 0x1234 {
		t.Fatalf("事务 ID = %#x，想要 0x1234", got)
	}
	if got := binary.BigEndian.Uint16(q[2:4]); got != 0x0100 {
		t.Fatalf("flags = %#x，想要 RD=1（0x0100）", got)
	}
	if got := binary.BigEndian.Uint16(q[4:6]); got != 1 {
		t.Fatalf("QDCOUNT = %d，想要 1", got)
	}
	if q[12] != 5 || string(q[13:18]) != "speed" {
		t.Fatalf("第一个标签不是 speed: %q", q[12:19])
	}
	// 尾部必须是 00 00 01 00 01（名尾 + A + IN）。
	tail := q[len(q)-5:]
	want := []byte{0, 0, 1, 0, 1}
	for i := range want {
		if tail[i] != want[i] {
			t.Fatalf("问题段尾部 = %v，想要 %v", tail, want)
		}
	}
	if _, err := buildDNSQuery(1, ""); err == nil {
		t.Fatal("空查询名必须报错")
	}
}

// TestDNSProbeResponseParsing 守应答解析：CNAME + 压缩指针 + A 混在一起是常态。
func TestDNSProbeResponseParsing(t *testing.T) {
	msg := mustTestResponse(t, 0x1234, [4]byte{172, 66, 0, 218})
	rc, ips, err := parseDNSResponse(msg)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if rc != 0 {
		t.Fatalf("rcode = %d，想要 0", rc)
	}
	if len(ips) != 1 || ips[0] != "172.66.0.218" {
		t.Fatalf("A 记录 = %v，想要 [172.66.0.218]", ips)
	}
	if _, _, err := parseDNSResponse([]byte{1, 2, 3}); err == nil {
		t.Fatal("短报文必须报错")
	}
}

// TestDNSProbeDetectsFakeIP 守「fake-ip / 真实 IP / 空应答」三分。
//
// 这三者在真机上对应三种完全不同的下一刀，判错一个字，下一版就会打错地方。
func TestDNSProbeDetectsFakeIP(t *testing.T) {
	fake := DNSProbe{Server: "198.18.0.2:53", IPs: []string{"198.19.0.7"}, Took: 3 * time.Millisecond}
	if !fake.Fake() {
		t.Fatal("198.19.0.7 必须判成 fake-ip")
	}
	if !strings.Contains(fake.String(), "fake-ip 198.19.0.7") {
		t.Fatalf("fake-ip 措辞不对: %s", fake.String())
	}
	real := DNSProbe{Server: "198.18.0.2:53", IPs: []string{"172.66.0.218"}, Took: 180 * time.Millisecond}
	if real.Fake() {
		t.Fatal("172.66.0.218 不该判成 fake-ip")
	}
	if !strings.Contains(real.String(), "真实 172.66.0.218") {
		t.Fatalf("真实 IP 措辞不对: %s", real.String())
	}
	empty := DNSProbe{Server: "198.18.0.2:53"}
	if !strings.Contains(empty.String(), "空应答") {
		t.Fatalf("空应答必须单独成词（Go 的 No address associated 就是这种）: %s", empty.String())
	}
	nx := DNSProbe{Server: "198.18.0.2:53", RCode: 3}
	if !strings.Contains(nx.String(), "NXDOMAIN") {
		t.Fatalf("rcode 措辞不对: %s", nx.String())
	}
	to := DNSProbe{Server: "198.18.0.2:53", Err: "无应答（超时）"}
	if !strings.Contains(to.String(), "无应答") {
		t.Fatalf("超时措辞不对: %s", to.String())
	}
}

// TestDNSProbeAgainstLocalServer 走一次真的 UDP 往返：组包 → 发送 → 校验事务 ID
// → 解析，全链一次过。没有这条，前三条例题全绿也说明不了「发出去的查询能被认出」。
func TestDNSProbeAgainstLocalServer(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("本机开不了 UDP socket: %v", err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 1500)
		n, from, err := pc.ReadFrom(buf)
		if err != nil || n < 12 {
			return
		}
		id := binary.BigEndian.Uint16(buf[:2])
		resp, err := buildTestResponse(id, [4]byte{198, 19, 0, 7})
		if err != nil {
			return
		}
		// buildTestResponse 里的事务 ID 来自参数，这里必须原样回给客户端。
		_, _ = pc.WriteTo(resp, from)
	}()
	p := ProbeDNS(context.Background(), pc.LocalAddr().String(), "speed.cloudflare.com", 2*time.Second)
	if p.Err != "" {
		t.Fatalf("往返失败: %s", p.Err)
	}
	if len(p.IPs) != 1 || p.IPs[0] != "198.19.0.7" {
		t.Fatalf("应答地址 = %v，想要 [198.19.0.7]", p.IPs)
	}
	if !p.Fake() {
		t.Fatal("198.19.0.7 必须判成 fake-ip")
	}
}

// TestDNSDiagnosisVerdict 守判读表：五种观察 → 五句不同的下一刀。
func TestDNSDiagnosisVerdict(t *testing.T) {
	peer := func(p DNSProbe) []DNSProbe {
		p.Server = "198.18.0.2:53"
		return []DNSProbe{p, {Server: "1.1.1.1:53", Err: "无应答（超时）"}}
	}
	cases := []struct {
		name    string
		probes  []DNSProbe
		hostIPs []string
		hostWhy string
		want    string
	}{
		{
			name:    "hijack 没接住",
			probes:  peer(DNSProbe{Err: "无应答（超时）"}),
			hostWhy: "超时",
			want:    "hijack 没接住",
		},
		{
			name:    "hijack 接住了但回了真实 IP",
			probes:  peer(DNSProbe{IPs: []string{"172.66.0.218"}, Took: time.Millisecond}),
			hostIPs: []string{"172.66.0.218"},
			want:    "fake-ip 没生效",
		},
		{
			name:    "内核答了 fake-ip 但宿主栈没拿到",
			probes:  peer(DNSProbe{IPs: []string{"198.19.0.7"}, Took: time.Millisecond}),
			hostWhy: "无地址（NODATA/NXDOMAIN）",
			want:    "宿主栈没走 tun DNS",
		},
		{
			name:    "全链路正常",
			probes:  peer(DNSProbe{IPs: []string{"198.19.0.7"}, Took: time.Millisecond}),
			hostIPs: []string{"198.19.0.7"},
			want:    "DNS 这条链正常",
		},
		{
			name:    "内核答不出 A",
			probes:  peer(DNSProbe{IPs: nil}),
			hostWhy: "超时",
			want:    "空应答",
		},
	}
	for _, c := range cases {
		got := DNSDiagnosisVerdict(c.probes, c.hostIPs, c.hostWhy)
		if !strings.Contains(got, c.want) {
			t.Errorf("%s：判读 = %q，必须含 %q", c.name, got, c.want)
		}
	}
}

// TestFormatDNSDiagnosisKeepsHostStack 守整行格式：宿主栈那一项必须在，
// 否则「内核答了而宿主栈没答」这个最关键的对照就没了。
func TestFormatDNSDiagnosisKeepsHostStack(t *testing.T) {
	probes := []DNSProbe{
		{Server: "198.18.0.2:53", IPs: []string{"198.19.0.7"}, Took: 2 * time.Millisecond},
		{Server: "1.1.1.1:53", Err: "无应答（超时）"},
		{Server: "8.8.8.8:53", IPs: []string{"172.66.0.218"}, Took: 180 * time.Millisecond},
	}
	line := FormatDNSDiagnosis(probes, DNSProbeName, nil, "超时")
	for _, want := range []string{"查询 " + DNSProbeName, "198.18.0.2:53→fake-ip", "8.8.8.8:53→真实", "宿主栈→超时"} {
		if !strings.Contains(line, want) {
			t.Errorf("诊断行缺 %q: %s", want, line)
		}
	}
}

// mustTestResponse 是 buildTestResponse 的测试壳（组装失败直接判失败）。
func mustTestResponse(t *testing.T, id uint16, a [4]byte) []byte {
	t.Helper()
	buf, err := buildTestResponse(id, a)
	if err != nil {
		t.Fatalf("造应答失败: %v", err)
	}
	return buf
}

// buildTestResponse 造一份最小应答：一个 CNAME（带压缩指针）+ 一个 A。
//
// 真机的应答几乎都是这个形状，用纯 A 的例文测不出解析器对指针的处理。
// 不接 *testing.T：上面那个 UDP 回环用例要在 goroutine 里调它。
func buildTestResponse(id uint16, a [4]byte) ([]byte, error) {
	buf := make([]byte, 12)
	binary.BigEndian.PutUint16(buf[0:], id)
	binary.BigEndian.PutUint16(buf[2:], 0x8180) // QR + RD + RA
	binary.BigEndian.PutUint16(buf[4:], 1)      // QDCOUNT
	binary.BigEndian.PutUint16(buf[6:], 2)      // ANCOUNT
	q, err := buildDNSQuery(id, DNSProbeName)
	if err != nil {
		return nil, err
	}
	buf = append(buf, q[12:]...) // 问题段
	// 第 1 条：<指针 0x0c> CNAME 2 字节 rdata（压缩指针，指向问题段的域名）
	buf = append(buf, 0xc0, 0x0c, 0, 5, 0, 1, 0, 0, 0, 60, 0, 2, 0xc0, 0x0c)
	// 第 2 条：<指针 0x0c> A 4 字节
	buf = append(buf, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
	buf = append(buf, a[0], a[1], a[2], a[3])
	return buf, nil
}

package warp

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"
)

// 一行真实的 VPN Gate CSV 形状（配置列是 base64 的 .ovpn）。
func vpnGateLine(host, ip, cc, operator, cfg string) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(cfg))
	return fmt.Sprintf("%s,%s,0,12,189218132,Japan,%s,3,10,20,30,,%s,,%s", host, ip, cc, operator, b64)
}

func TestParseVPNGateCSV(t *testing.T) {
	line := vpnGateLine("public-vpn-153", "219.100.37.109", "JP",
		"Daiyuu Nobori_ Japan. Academic Use Only.", sampleVPNGateConfig)
	text := "*\n#HostName,IP,Score,Ping,Speed,CountryLong,CountryShort,NumVpnSessions,Uptime,TotalUsers,TotalTraffic,LogType,Operator,Message,OpenVPN_ConfigData_Base64\n" + line + "\n"

	nodes := ParseVPNGateCSV(text)
	if len(nodes) != 1 {
		t.Fatalf("解析出 %d 个节点，期望 1", len(nodes))
	}
	n := nodes[0]
	// 落地地址以 .ovpn 的 remote 为准（CSV 的 IP 列偶尔与配置不一致）。
	if n.IP != "60.103.240.103" || n.Port != 1855 {
		t.Fatalf("节点地址 = %s:%d，期望 60.103.240.103:1855", n.IP, n.Port)
	}
	if n.Proto != "tcp" || n.CC != "JP" || n.Country != "Japan" {
		t.Fatalf("基本字段错误: %+v", n)
	}
	if n.PingMS != 12 || n.SpeedBps != 189218132 {
		t.Fatalf("自报指标错误: ping=%d speed=%d", n.PingMS, n.SpeedBps)
	}
	// public-vpn-* 是 VPN Gate 作者自己的机房 VPS（电脑版 CFnew 也按这个前缀排除）。
	if n.Class != "datacenter" || n.ClassSource != "host" {
		t.Fatalf("分类 = %s/%s，期望 datacenter/host", n.Class, n.ClassSource)
	}
	if n.Config == "" {
		t.Fatal("配置原文没有保留（连接时要用）")
	}
}

func TestParseVPNGateCSVSkipsBrokenRows(t *testing.T) {
	text := "#HostName,IP\n" +
		"broken,1.2.3.4\n" + // 列数不足
		vpnGateLine("x", "1.2.3.4", "JP", "", "") + "\n" // 配置为空
	if got := ParseVPNGateCSV(text); len(got) != 0 {
		t.Fatalf("坏行不应产生节点，得到 %d 个", len(got))
	}
}

// 分类规则直接决定界面上「家宽/机房」的标记，锁住三种典型输入。
func TestEnrichClassify(t *testing.T) {
	cases := []struct {
		name string
		r    ipAPIResult
		want string
	}{
		{
			name: "KT 家宽",
			r:    ipAPIResult{Status: "success", ISP: "Korea Telecom", AS: "AS4766 Korea Telecom"},
			want: "residential",
		},
		{
			name: "Vultr 机房（硬 ASN）",
			r:    ipAPIResult{Status: "success", ISP: "Vultr Holdings", AS: "AS20473 Vultr", Hosting: true},
			want: "datacenter",
		},
		{
			// 0.2.130 起有证据才下结论：无强证据保持未分类（2044b48）。
			// enrichClassify 不把 heuristicClass 的 unknown 写回，Class 留空。
			name: "证据不足",
			r:    ipAPIResult{Status: "success", ISP: "Some LLC", AS: "AS64500 Some LLC"},
			want: "",
		},
		{
			// 证据冲突时「家宽」标签的误判代价更大，明确判机房。
			name: "机房与住宅冲突",
			r:    ipAPIResult{Status: "success", ISP: "SoftBank", AS: "AS17676 SoftBank", Hosting: true},
			want: "datacenter",
		},
	}
	for _, c := range cases {
		n := VPNGateNode{}
		enrichClassify(&n, c.r)
		if n.Class != c.want {
			t.Errorf("%s: class = %q，期望 %q（isp=%s as=%s）", c.name, n.Class, c.want, n.ISP, n.AS)
		}
	}
}

// TestParseRealVPNGateSample 用一份真实的 iphone.txt 跑解析器。
//
// 默认跳过（仓库里不放 1.3 MB 的节点快照）；验证时：
//
//	$env:VPNGATE_SAMPLE='E:/XEHN/.research/vpngate/iphone.txt'; go test -run Real ./warp
func TestParseRealVPNGateSample(t *testing.T) {
	path := os.Getenv("VPNGATE_SAMPLE")
	if path == "" {
		t.Skip("未设置 VPNGATE_SAMPLE")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读样本失败: %v", err)
	}
	nodes := ParseVPNGateCSV(string(b))
	if len(nodes) < 20 {
		t.Fatalf("只解析出 %d 个节点，样本里应有几十个", len(nodes))
	}
	byClass := map[string]int{}
	byCC := map[string]int{}
	for _, n := range nodes {
		if n.Config == "" || n.IP == "" || n.Port == 0 {
			t.Fatalf("节点字段不完整: %+v", n)
		}
		// 配置必须能被连接路径再解析一次（否则抓下来的列表看着有、连不上）。
		if _, perr := ParseOpenVPNConfig(n.Config); perr != nil {
			t.Fatalf("节点 %s 的配置无法解析: %v", n.ID, perr)
		}
		byClass[n.Class]++
		byCC[n.CC]++
	}
	t.Logf("解析 %d 个节点，分类 %v，国家 %v", len(nodes), byClass, byCC)
}

func TestParseASN(t *testing.T) {
	for in, want := range map[string]int{
		"AS4766 Korea Telecom": 4766,
		"as20473 vultr":        20473,
		"Korea Telecom":        0,
		"AS":                   0,
	} {
		if got := parseASN(in); got != want {
			t.Errorf("parseASN(%q) = %d，期望 %d", in, got, want)
		}
	}
}

// TestParseVPNGateCSVOrderIgnoresSelfReportedSpeed 钉住 0.2.199 的排序修正。
//
// 真机 0.2.198（2026-12-15 12:5x）三轮的首选，自报速度分别是
// 73760 / 163927 / **692047** KB/s，而「实测」全是「未测」。692047 KB/s
// ≈ 676 MB/s，不是任何真实链路能达到的吞吐。
//
// 根因：parseVPNGateCSV 解析完就按 SpeedBps 降序排，而本文件头写着
// 「CSV 里的 Ping/Speed 是节点自报值，未经实测，不能当可用性证据」。
// 于是列表顺序完全由节点自报的名次决定，第一个就成了「首选」。
//
// 修正后：都为未测时保持 CSV 源顺序，不许自报值抢先。
func TestParseVPNGateCSVOrderIgnoresSelfReportedSpeed(t *testing.T) {
	// 故意把自报 Speed 造得和源顺序**相反**：若还按 Speed 排，顺序会被翻过来。
	mk := func(ip, speed string) string {
		cfg := strings.Replace(sampleVPNGateConfig, "60.103.240.103", ip, 1)
		b64 := base64.StdEncoding.EncodeToString([]byte(cfg))
		// 列序：HostName,IP,Score,Ping,Speed,...
		return fmt.Sprintf("h-%s,%s,0,12,%s,Thailand,TH,3,10,20,30,,op,,%s", ip, ip, speed, b64)
	}
	text := "*\n" +
		"#HostName,IP,Score,Ping,Speed,CountryLong,CountryShort,NumVpnSessions,Uptime,TotalUsers,TotalTraffic,LogType,Operator,Message,OpenVPN_ConfigData_Base64\n" +
		mk("10.0.0.1", "1000") + "\n" + // 源顺序第 1，自报最小
		mk("10.0.0.2", "692047") + "\n" + // 自报 676 MB/s（真机里那个荒谬值）
		mk("10.0.0.3", "5000") + "\n"

	nodes := ParseVPNGateCSV(text)
	if len(nodes) != 3 {
		t.Fatalf("解析出 %d 个节点，期望 3", len(nodes))
	}
	got := []string{nodes[0].IP, nodes[1].IP, nodes[2].IP}
	want := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("顺序 = %v，期望保持 CSV 源顺序 %v"+
				"（自报 Speed 不能决定首选的先后）", got, want)
		}
	}
	// 自报值本身要原样保留：它仍是界面展示的参考，只是不再当排序键。
	if nodes[1].SpeedBps != 692047 {
		t.Fatalf("自报 Speed 被改动了：%d", nodes[1].SpeedBps)
	}
	// 解析完不该有实测延迟（探测还没跑），所以「未测」的语义不能被悄悄改成 0ms 实测。
	for _, n := range nodes {
		if n.LatencyMS != 0 {
			t.Fatalf("%s 解析阶段就有实测延迟 %dms，不该发生", n.IP, n.LatencyMS)
		}
	}
}

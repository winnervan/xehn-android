package subout

// trace 探针的格式与目标地址（0.2.150）。
//
// 两件事都出现过真机故障，所以钉成不变量：
//   ① 目标必须是**字面 IP + HTTPS**。http://1.1.1.1/ 在 80 端口对任何路径
//      都回 301 → https://1.1.1.1/，探测端跟随后半段连不上 443 就报
//      `failed to get the second response … context deadline exceeded`，
//      健康中继被判死。
//   ② trace 文本是外部约定（每行 key=value，末尾空行），解析坏了会让
//      「出口 IP」无声地变空。

import (
	"strings"
	"testing"
)

func TestTraceURLByIPIsLiteralIPAndHTTPS(t *testing.T) {
	if !strings.HasPrefix(TraceURLByIP, "https://") {
		t.Errorf("trace 探针必须走 HTTPS（http 会被 301 到 https，多一跳）：%s", TraceURLByIP)
	}
	// 字面 IP：不能出现字母域名，否则出口还没起来时解析不了（先有鸡还是先有蛋）。
	host := strings.TrimPrefix(TraceURLByIP, "https://")
	host = host[:strings.IndexByte(host, '/')]
	for _, r := range host {
		if !(r >= '0' && r <= '9') && r != '.' {
			t.Fatalf("trace 探针的 host 必须是字面 IP，实际是 %q（完整：%s）", host, TraceURLByIP)
		}
	}
}

func TestParseTrace(t *testing.T) {
	body := "fl=22f104\n" +
		"h=1.1.1.1\n" +
		"ip=138.64.83.11\n" +
		"ts=1765432100.123\n" +
		"visit_scheme=https\n" +
		"uag=curl/8.5.0\n" +
		"colo=NRT\n" +
		"sliver=none\n" +
		"http=http/1.1\n" +
		"loc=JP\n" +
		"tls=TLSv1.3\n" +
		"sni=plaintext\n" +
		"warp=off\n" +
		"gateway=off\n" +
		"\n"
	got := ParseTrace(body)
	want := TraceInfo{IP: "138.64.83.11", Country: "JP", Colo: "NRT", Warp: "off"}
	if got != want {
		t.Fatalf("ParseTrace = %+v，想要 %+v", got, want)
	}
}

func TestParseTraceWarpOn(t *testing.T) {
	// 回退到前置 WARP 时必须是 on —— 这是「中继没在转发」的那个信号。
	got := ParseTrace("ip=104.28.211.86\nloc=JP\ncolo=NRT\nwarp=on\n\n")
	if got.Warp != "on" {
		t.Fatalf("warp 字段没解析出来：%+v", got)
	}
	if got.IP != "104.28.211.86" {
		t.Fatalf("ip 字段没解析出来：%+v", got)
	}
}

func TestParseTraceGarbage(t *testing.T) {
	// 不是 trace（比如某个门户页 / 空响应）必须返回空 IP，让调用方当失败处理，
	// 而不是把「ip 没解析到」当成「出口 IP 是空串」写进快照。
	for _, body := range []string{"", "<html>blocked</html>", "no equals sign here"} {
		if got := ParseTrace(body); got.IP != "" {
			t.Fatalf("ParseTrace(%q) 不该给出 IP：%+v", body, got)
		}
	}
}

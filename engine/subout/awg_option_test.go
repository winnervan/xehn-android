package subout

import "testing"

// TestAWGOptionOnlyEngineVerifiedKeys 钉住「渲染的 amnezia-wg-option 只能含
// 引擎验证过的键」。
//
// 踩过两次坑（真机日志为证）：
//
//	① s1/s2=0 + h1..h4=1..4 → `awg: transport packet lined up with another msg type`
//	② h1..h4=1234567… → 警告消失，但对端（Cloudflare 边端只认标准类型 1..4）
//	   直接丢包，握手永远完不成
//
// 引擎自己的 amneziawg-go 只设 jc/jmin/jmax/i1，在同一端点上稳定握手成功。
// 所以这里只允许这四个键 + 可选 i1；其余交给 mihomo 内置库的默认值。
func TestAWGOptionOnlyEngineVerifiedKeys(t *testing.T) {
	out, err := renderWARPBase(&WARPBase{
		PrivateKey: "priv", PeerPublicKey: "pub", Address4: "172.16.0.2/32",
		Endpoint: "8.8.8.8:2408", MTU: 1280,
		Jc: 6, Jmin: 10, Jmax: 50,
		I1: "<b 0xdeadbeef>",
	})
	if err != nil {
		t.Fatalf("renderWARPBase: %v", err)
	}
	awg, ok := out["amnezia-wg-option"].(map[string]any)
	if !ok {
		t.Fatalf("没有 amnezia-wg-option：%v", out)
	}
	allowed := map[string]bool{"jc": true, "jmin": true, "jmax": true, "i1": true}
	for k := range awg {
		if !allowed[k] {
			t.Fatalf("多渲染了 %q —— 类型号/junk 大小必须交给库默认值，"+
				"否则对端（标准 WireGuard 边端）不认：%v", k, awg)
		}
	}
	for _, k := range []string{"jc", "jmin", "jmax", "i1"} {
		if awg[k] == nil {
			t.Fatalf("缺少 %s：%v", k, awg)
		}
	}
}

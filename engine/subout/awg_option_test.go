package subout

import "testing"

// TestAWGOptionHeadersDoNotCollide 钉住「h1..h4 不能与真实消息类型重合」。
//
// WireGuard 的真实类型是 1..4（handshake init / response / cookie / transport data）。
// 历史上这里写成了 h1:1,h2:2,h3:3,h4:4 —— 于是 mihomo 侧一直报
//
//	awg: transport packet lined up with another msg type
//
// 前置（warp-base）永远起不来，OpenVPN 自然全灭（真机 2026-12-11 09:1x）。
func TestAWGOptionHeadersDoNotCollide(t *testing.T) {
	out, err := renderWARPBase(&WARPBase{
		PrivateKey: "priv", PeerPublicKey: "pub", Address4: "172.16.0.2/32",
		Endpoint: "8.8.8.8:2408", MTU: 1280,
		Jc: 6, Jmin: 10, Jmax: 50,
	})
	if err != nil {
		t.Fatalf("renderWARPBase: %v", err)
	}
	awg, ok := out["amnezia-wg-option"].(map[string]any)
	if !ok {
		t.Fatalf("没有 amnezia-wg-option：%v", out)
	}
	for k, bad := range map[string]any{"h1": 1, "h2": 2, "h3": 3, "h4": 4, "s1": 0, "s2": 0} {
		if awg[k] == bad {
			t.Fatalf("%s 仍是冲突值 %v（必须避开真实消息类型 1..4；s1/s2 不能为 0）", k, bad)
		}
	}
	seen := map[any]bool{}
	for _, k := range []string{"h1", "h2", "h3", "h4"} {
		v := awg[k]
		if v == nil {
			t.Fatalf("缺少 %s", k)
		}
		if seen[v] {
			t.Fatalf("%s 与其它 h 值重复：%v", k, v)
		}
		seen[v] = true
	}
	for _, k := range []string{"jc", "jmin", "jmax"} {
		if awg[k] == nil {
			t.Fatalf("缺少 %s", k)
		}
	}
}

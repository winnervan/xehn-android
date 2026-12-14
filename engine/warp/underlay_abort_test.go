package warp

import (
	"testing"
	"time"
)

// 0.2.194：MASQUE 钉扎不匹配是**确定性**失败，不该反复重试。
//
// 真机 0.2.193 冷启动那 4 轮阶梯里，同一条
// `x509: no valid chains built: remote endpoint has a different public key
// than what we trust in config.json` 出现 40+ 次。它说的是本机 config.json
// 里钉的公钥跟 Cloudflare 当前端点对不上 —— 换 IP、换端口、等网络都不会变好。
func TestMasquePinFailure(t *testing.T) {
	hit := []string{
		"MASQUE(h2) 建流失败：https://cloudflareaccess.com 被拒：connect-ip: " +
			"failed to send request: Connect \"https://cloudflareaccess.com\": " +
			"x509: no valid chains built: remote endpoint has a different public key " +
			"than what we trust in config.json",
		"x509: cannot verify signature: algorithm unimplemented",
	}
	for _, m := range hit {
		if !masquePinFailure(m) {
			t.Errorf("该判成钉扎失败：%s", m)
		}
	}
	// 反向约束：一般的网络/握手失败**不能**算钉扎失败 —— 那些恰恰是换端点可能翻盘的。
	miss := []string{
		"",
		"context canceled",
		"MASQUE 在 15s 内没有可用端点",
		"OpenVPN 握手失败: AUTH_FAILED",
		"dial tcp 162.159.198.1:443: i/o timeout",
		"no such host",
	}
	for _, m := range miss {
		if masquePinFailure(m) {
			t.Errorf("不该判成钉扎失败：%s", m)
		}
	}
}

// 0.2.194：「本机没有网络」要能与「这条端点不行」分开。
//
// 前者出现时换协议/换端点全是白等（真机 0.2.193 为此烧掉 4 轮阶梯）；
// 后者必须继续换，否则一次坏运气就变成功能不可用。
func TestNoNetworkFailure(t *testing.T) {
	hit := []string{
		`MASQUE 注册失败: POST /reg: Post "https://api.cloudflareclient.com/v0a4471/reg": ` +
			`dial tcp: lookup api.cloudflareclient.com: no such host`,
		"dial tcp: connect: network is unreachable",
		"dial tcp 1.2.3.4:443: connect: no route to host",
		"lookup example.com: Temporary failure in name resolution",
	}
	for _, m := range hit {
		if !noNetworkFailure(m) {
			t.Errorf("该判成「没有网络」：%s", m)
		}
	}
	miss := []string{
		"",
		"context canceled",
		"MASQUE 在 15s 内没有可用端点（试了 5 次）",
		"openvpn authentication failed: AUTH_FAILED",
		"x509: no valid chains built: remote endpoint has a different public key " +
			"than what we trust in config.json",
		"i/o timeout",
	}
	for _, m := range miss {
		if noNetworkFailure(m) {
			t.Errorf("不该判成「没有网络」：%s", m)
		}
	}
}

// 窗口边界直接决定「下次还试不试 masque」，必须钉死。
func TestMasquePinBlocked(t *testing.T) {
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	if masquePinBlocked(now, time.Time{}) {
		t.Fatal("从没失败过时不该跳过 masque")
	}
	if !masquePinBlocked(now, now.Add(-time.Minute)) {
		t.Fatal("刚失败过必须跳过")
	}
	// 窗口边界：恰好等于窗口长度时**不再**跳过（给「换了网络/配置」留出路）。
	if masquePinBlocked(now, now.Add(-masquePinFailWindow)) {
		t.Fatal("窗口到点后应重新允许尝试")
	}
	if !masquePinBlocked(now, now.Add(-masquePinFailWindow+time.Second)) {
		t.Fatal("窗口内仍要跳过")
	}
}

// 只挡 masque 系：wg/awg 不走这套证书，不能被误伤。
func TestSkipProtoNowOnlyBlocksMasque(t *testing.T) {
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	pin := now.Add(-time.Minute)
	for _, p := range []string{protoWG, protoAWG, "", "wwarp"} {
		if skip, why := skipProtoNow(p, now, pin); skip {
			t.Errorf("快协议/未知协议不该被钉扎失败挡住：%q（%s）", p, why)
		}
	}
	// 只有 h2 被挡：h3 的失败原因在真机上是 context canceled（我们自己的预算到了），
	// 没有 x509 证据，不能因为 h2 的配置问题把它一起封掉。
	skip, why := skipProtoNow(protoMASQUEH2, now, pin)
	if !skip {
		t.Fatalf("%q 在钉扎失败后应跳过", protoMASQUEH2)
	}
	if why == "" {
		t.Fatal("跳过时必须给原因")
	}
	if skip, _ := skipProtoNow(protoMASQUE, now, pin); skip {
		t.Fatal("masque(h3) 不该被 h2 的钉扎失败连带封掉")
	}
	// 没有钉扎记录时 masque 照试。
	if skip, _ := skipProtoNow(protoMASQUEH2, now, time.Time{}); skip {
		t.Error("没有钉扎记录时不该跳过 masque")
	}
}

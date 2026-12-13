package warp

import "testing"

// TestTunnelProbeTargetsFallBack 是 0.2.170 的**行为合同**。
//
// 真机 0.2.169 三轮里两轮是 `tunnel=n/a`，原文：
//
//	[vpn] 测速流中断：failed to connect to speed.cloudflare.com/172.66.0.218 (port 443)
//	      from /198.18.0.1 after 5000ms
//	[selfcheck] egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
//
// 而同一份日志里 `1.1.1.1:443` 一行接一行全是通的 —— 隧道在转发，只是
// `speed.cloudflare.com` 那两个 IP 这一轮连不上。用一个目标量吞吐，
// 目标一抖整份诊断就失真，而 [selfcheck] 的 verdict 全靠这个数字。
func TestTunnelProbeTargetsFallBack(t *testing.T) {
	if len(tunnelProbeTargets) < 2 {
		t.Fatalf("测速目标只有 %d 个：单一目标一抖就是 n/a（真机 0.2.169 两轮如此）",
			len(tunnelProbeTargets))
	}
	// 反过来也不能留「从来没成过」的目标：每多一个就多拖 8 秒预算。
	// 0.2.171 真机 cachefly 在 DNS 上就 i/o timeout，已移除。
	for _, tgt := range tunnelProbeTargets {
		if tgt.host == "cachefly.cachefly.net" {
			t.Error("cachefly 在真机上从来没有成过（DNS 超时），留着只拖时间")
		}
	}

	// 第一条必须保留现有的 Cloudflare 快路：它有已验证的字面 IP，
	// 0.2.169 第一轮正是它跑出 1071 KB/s。换成需要 DNS 的目标会把快路丢掉。
	if tunnelProbeTargets[0].host != probeSpeedHost {
		t.Fatalf("首个测速目标应是 %q（有字面 IP 快路），实际 %q",
			probeSpeedHost, tunnelProbeTargets[0].host)
	}

	// 每个目标都必须带真实的大文件路径。speedProbeVia 会把路径写死成
	// `/__down?bytes=...`，在 proof.ovh / cachefly 上就是 404（那样回退等于没回退）。
	seenHost := map[string]bool{}
	seenPath := map[string]bool{}
	for i, tgt := range tunnelProbeTargets {
		if tgt.host == "" {
			t.Errorf("第 %d 个目标没有 host", i)
		}
		if tgt.path == "" || tgt.path[0] != '/' {
			t.Errorf("第 %d 个目标（%s）的 path=%q 不是绝对路径：speedProbePathViaTO 会拼出非法请求",
				i, tgt.host, tgt.path)
		}
		if seenHost[tgt.host] {
			t.Errorf("目标 host 重复：%s", tgt.host)
		}
		if seenPath[tgt.path] {
			t.Errorf("目标 path 重复：%s", tgt.path)
		}
		seenHost[tgt.host] = true
		seenPath[tgt.path] = true
	}

	// 回退源里必须包含 0.2.110 真机验证过能出数据的那个（speedURLs 的第一位）。
	// 没有它，回退就只是「换个域名再失败一次」。
	found := false
	for _, tgt := range tunnelProbeTargets {
		if tgt.host == "proof.ovh.net" {
			found = true
		}
	}
	if !found {
		t.Error("回退目标里没有 proof.ovh.net：那是 0.2.110 唯一在真机上跑出过 3.4 MB/s 的源")
	}
}

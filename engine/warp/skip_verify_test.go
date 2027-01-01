package warp

// 0.2.242（审计 P0）：SkipPreferVerify 的短路必须在 warp.Dial 入口完成 ——
// 旧位置在 dialWGTunnel 的候选循环里，之前已经建了 candidates 与整套 netstack
// 隧道再关掉，真机第 3/4 次连接前置 217/179ms 就通了却仍占 6.4s / 5.2s。

import (
	"context"
	"testing"
)

func TestDialSkipPreferVerifyShortCircuits(t *testing.T) {
	for _, proto := range []string{"", protoAWG, protoWG} {
		s, err := Dial(context.Background(), Options{
			Proto:            proto,
			Prefer:           "1.2.3.4:2408",
			SkipPreferVerify: true,
		})
		if err != nil {
			t.Fatalf("proto=%q：跳过预验的缓存命中不应报错：%v", proto, err)
		}
		if s == nil || s.Endpoint != "1.2.3.4:2408" {
			t.Fatalf("proto=%q：应直接返回缓存端点的会话，实际 %#v", proto, s)
		}
		if s.tn != nil {
			t.Fatalf("proto=%q：短路的会话不应带 netstack 隧道（白建白拆）", proto)
		}
	}
}

func TestDialSkipPreferVerifyNeedsEndpoint(t *testing.T) {
	// 没有缓存端点（Prefer 为空）时不得走短路 —— 必须真的去拨号
	// （这里没有账户/端点池，会以错误返回，而不是给出假会话）。
	s, err := Dial(context.Background(), Options{
		Proto:            "awg",
		SkipPreferVerify: true,
		Budget:           1,
	})
	if err == nil && s != nil && s.Endpoint != "" {
		t.Fatalf("Prefer 为空时不应短路返回会话：%#v", s)
	}
}

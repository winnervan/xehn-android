package engine

import "testing"

func TestFrontSpikeVerdict(t *testing.T) {
	cases := []struct {
		name  string
		ok    int
		maxMs int
		want  bool
	}{
		{"单次 1266ms", 1, 1266, true},
		{"刚好 1000ms", 1, 1000, true},
		{"999ms 不算尖峰", 1, 999, false},
		{"没有成功心跳", 0, 1266, false},
	}
	for _, c := range cases {
		if got := frontSpikeVerdict(c.ok, c.maxMs); got != c.want {
			t.Fatalf("%s：frontSpikeVerdict(%d, %d) = %v，期望 %v", c.name, c.ok, c.maxMs, got, c.want)
		}
	}
}

func TestFrontWatchSpike(t *testing.T) {
	w := newFrontWatch(nil)
	w.note(1266, "", nil)
	if !w.spike() {
		t.Fatal("单次 1266ms 成功心跳应判为 spike")
	}
	w2 := newFrontWatch(nil)
	w2.note(999, "", nil)
	if w2.spike() {
		t.Fatal("999ms 不该判为 spike")
	}
}

func TestFrontJitterVerdict(t *testing.T) {
	cases := []struct {
		name      string
		laggyNow  bool
		rawFlaps  int
		spikeNow  bool
		handshake bool
		want      bool
	}{
		{"原 slowStreak 判据成立", true, 0, false, true, true},
		{"累计重握手过阈值", false, frontFlapsDead, false, true, true},
		{"单次高延迟且中继全无握手", false, 0, true, false, true},
		{"单次高延迟但已有中继握手", false, 0, true, true, false},
		{"无尖峰无抖动", false, 0, false, false, false},
	}
	for _, c := range cases {
		if got := frontJitterVerdict(c.laggyNow, c.rawFlaps, c.spikeNow, c.handshake); got != c.want {
			t.Fatalf("%s：得到 %v，期望 %v", c.name, got, c.want)
		}
	}
}

func TestOpenVPNWatchAnyHandshakeComplete(t *testing.T) {
	w := newOpenVPNWatch(nil, nil)
	if w.anyHandshakeComplete() {
		t.Fatal("没有观测到握手时不该为 true")
	}
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle")
	if w.anyHandshakeComplete() {
		t.Fatal("sent ping packet 是保活，不算 handshake complete")
	}
	w.observe("[mihomo] [OpenVPN](openvpn-exit~1) handshake complete: prefixes=[10.211.1.45/32]")
	if !w.anyHandshakeComplete() {
		t.Fatal("handshake complete 应被 anyHandshakeComplete 看到")
	}
}

package warp

import "testing"

func TestClassifyProtectAddress(t *testing.T) {
	cases := []struct {
		addr string
		want string
	}{
		{"", "unknown"},
		{"8.6.112.156:2408", "dial_target"},
		{"example.com:443", "dial_target"},
		{"[2606:4700::1]:2408", "dial_target"},
		{"2606:4700::1", "dial_target"},
		{"8.6.112.156", "dial_target"},
		{"0.0.0.0:0", "local_bind"},
		{"[::]:0", "local_bind"},
		{":0", "local_bind"},
		{"0.0.0.0", "local_bind"},
		{"::", "local_bind"},
		{"127.0.0.1:8080", "loopback"},
		{"[::1]:8080", "loopback"},
		{"not-an-address", "unknown"},
		{"foo:bar", "unknown"},
	}
	for _, c := range cases {
		if got := classifyProtectAddress(c.addr); got != c.want {
			t.Errorf("classifyProtectAddress(%q) = %q, want %q", c.addr, got, c.want)
		}
	}
}

func TestProtectStatsSnapshotAndReset(t *testing.T) {
	resetProtectStatsForTest()
	defer resetProtectStatsForTest()
	t.Cleanup(resetProtectStatsForTest)

	if ok, fail, why := ProtectStats(); ok != 0 || fail != 0 || why != "" {
		t.Fatalf("reset 后应为 0/0/\"\"，实际 %d/%d/%q", ok, fail, why)
	}

	noteProtect(true, "8.6.112.156:2408")
	snap := ProtectStatsSnapshot()
	if snap.OK != 1 || snap.Fail != 0 {
		t.Fatalf("首次成功计数不对：%+v", snap)
	}
	if c := snap.ByClass["dial_target"]; c.OK != 1 || c.Fail != 0 {
		t.Fatalf("dial_target 成功计数不对：%+v", c)
	}

	noteProtect(false, "0.0.0.0:0")
	snap = ProtectStatsSnapshot()
	if snap.Fail != 1 || snap.FirstFail != "0.0.0.0:0" || snap.LastFail != "0.0.0.0:0" {
		t.Fatalf("首次失败地址不对：%+v", snap)
	}
	if c := snap.ByClass["local_bind"]; c.Fail != 1 {
		t.Fatalf("local_bind 失败计数不对：%+v", c)
	}

	noteProtect(false, "8.6.112.156:2408")
	snap = ProtectStatsSnapshot()
	if snap.Fail != 2 || snap.FirstFail != "0.0.0.0:0" {
		t.Fatalf("首次失败地址被改写或失败数不对：%+v", snap)
	}
	if snap.LastFail != "8.6.112.156:2408" {
		t.Fatalf("最近失败地址没更新：%+v", snap)
	}
	if c := snap.ByClass["dial_target"]; c.Fail != 1 {
		t.Fatalf("dial_target 失败计数不对：%+v", c)
	}

	if ok, fail, why := ProtectStats(); ok != 1 || fail != 2 || why != "0.0.0.0:0" {
		t.Fatalf("ProtectStats 兼容返回不对：%d/%d/%q", ok, fail, why)
	}

	resetProtectStatsForTest()
	snap = ProtectStatsSnapshot()
	if snap.OK != 0 || snap.Fail != 0 || snap.FirstFail != "" || snap.LastFail != "" || len(snap.ByClass) != 0 {
		t.Fatalf("再次 reset 后未清空：%+v", snap)
	}
}

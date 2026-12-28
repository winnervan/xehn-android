package engine

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// 0.2.230：WARP 上次成功端点缓存按 24 小时过期。
//
// 需求原文：「上次成功端点存本地，连接先试它，通了直接用，不通才走完整试检；
// 缓存 24 小时过期」。
//
// 这里只测行为：写进去 → 24 小时内取到、过期后取不到、重启后仍然生效、
// 老格式（没有时间戳）一律当过期。不检查源码里写了什么。

func writeLastGoodFile(t *testing.T, b *warpBackend, entries map[string]lastEndpoint) {
	t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal last-endpoint: %v", err)
	}
	if err := os.WriteFile(b.lastGoodPath(), data, 0o600); err != nil {
		t.Fatalf("write last-endpoint.json: %v", err)
	}
}

func TestLastEndpointCacheFreshThenExpiresAt24h(t *testing.T) {
	dir := t.TempDir()
	b := &warpBackend{workDir: dir}
	addr := "8.6.112.92:2408"

	b.rememberEndpoint("awg", addr)
	if got := b.preferEndpoint("awg"); got != addr {
		t.Fatalf("刚成功过的端点应当取到，实际 %q", got)
	}

	// 换一个新 backend（模拟重启 App），刚从磁盘读到的还新鲜。
	b2 := &warpBackend{workDir: dir}
	if got := b2.preferEndpoint("awg"); got != addr {
		t.Fatalf("重启后 24h 内的缓存应当仍然生效，实际 %q", got)
	}

	now := time.Now().Unix()
	cases := []struct {
		name string
		age  time.Duration
		want string
	}{
		{"23 小时前：仍新鲜", 23 * time.Hour, addr},
		{"24 小时整：过期", 24 * time.Hour, ""},
		{"24 小时零 1 秒：过期", 24*time.Hour + time.Second, ""},
		{"25 小时前：过期", 25 * time.Hour, ""},
	}
	for _, c := range cases {
		// 每个用例重新起一个 backend：缓存是懒加载的，避免读到上一个用例的内存态。
		bb := &warpBackend{workDir: dir}
		writeLastGoodFile(t, bb, map[string]lastEndpoint{
			"awg": {Addr: addr, At: now - int64(c.age/time.Second)},
		})
		if got := bb.preferEndpoint("awg"); got != c.want {
			t.Errorf("%s：preferEndpoint=%q，期望 %q", c.name, got, c.want)
		}
	}
}

// 老格式（0.2.229 及之前的 proto -> "ip:port"）没有时间戳，无法判断新旧，
// 必须按过期处理 —— 否则「24 小时过期」形同虚设。
func TestLastEndpointLegacyFormatCountsAsExpired(t *testing.T) {
	dir := t.TempDir()
	b := &warpBackend{workDir: dir}
	legacy := []byte(`{"awg":"8.6.112.92:2408","wg":"162.159.193.1:2408"}`)
	if err := os.WriteFile(b.lastGoodPath(), legacy, 0o600); err != nil {
		t.Fatalf("write legacy last-endpoint.json: %v", err)
	}
	if got := b.preferEndpoint("awg"); got != "" {
		t.Fatalf("老格式没有时间戳，应当按过期处理，实际取到 %q", got)
	}
	// 重新成功一次之后就恢复新鲜。
	b.rememberEndpoint("awg", "8.6.112.92:2408")
	if got := b.preferEndpoint("awg"); got != "8.6.112.92:2408" {
		t.Fatalf("重新记住后应当新鲜，实际 %q", got)
	}
}

// 同一条端点再次成功必须刷新时间戳：否则一条一直好用的端点会在满 24 小时后
// 被当过期丢掉，下一轮又要完整试检。
func TestLastEndpointSuccessRefreshesTimestamp(t *testing.T) {
	dir := t.TempDir()
	b := &warpBackend{workDir: dir}
	addr := "8.6.112.92:2408"
	writeLastGoodFile(t, b, map[string]lastEndpoint{
		"awg": {Addr: addr, At: time.Now().Add(-23 * time.Hour).Unix()},
	})
	if got := b.preferEndpoint("awg"); got != addr {
		t.Fatalf("23h 前成功过的端点仍应取到，实际 %q", got)
	}
	b.rememberEndpoint("awg", addr)

	b2 := &warpBackend{workDir: dir}
	if got := b2.preferEndpoint("awg"); got != addr {
		t.Fatalf("再次成功后应当刷新到新鲜，实际 %q", got)
	}
	data, err := os.ReadFile(b.lastGoodPath())
	if err != nil {
		t.Fatalf("read last-endpoint.json: %v", err)
	}
	var stored map[string]lastEndpoint
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatalf("unmarshal last-endpoint.json: %v", err)
	}
	if age := time.Since(time.Unix(stored["awg"].At, 0)); age > time.Minute {
		t.Fatalf("时间戳没有刷新：还停留在 %v 前", age.Round(time.Second))
	}
}

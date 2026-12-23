package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xhwarp/android-engine/warp"
)

func TestResetWARPAccountClearsMemoryAndCredentials(t *testing.T) {
	dir := t.TempDir()
	b := &warpBackend{workDir: dir}
	creds := []string{
		"account.json", "front.json", "masque.json", "masque-outer.json", "outer.json",
	}
	for _, name := range creds {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(`{"private_key":"old"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(b.lastGoodPath(), []byte(`{"awg":"1.2.3.4:2408"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.verifiedPoolPath(), []byte(`[{"addr":"1.2.3.4:2408","proto":"awg","bps":1,"at":1}]`), 0o600); err != nil {
		t.Fatal(err)
	}

	b.accountJSON = `{"private_key":"old"}`
	b.accountFailStreak = 2
	b.activeExitName = "openvpn-exit~1"

	if !b.resetWARPAccount() {
		t.Fatal("resetWARPAccount 应成功")
	}
	if b.accountJSON != "" {
		t.Fatalf("b.accountJSON 未清空：%q（同进程会复用旧账号）", b.accountJSON)
	}
	if b.accountFailStreak != 0 || b.accountResetCount != 1 || b.activeExitName != "" {
		t.Fatalf("重置后状态不对：streak=%d count=%d active=%q",
			b.accountFailStreak, b.accountResetCount, b.activeExitName)
	}
	for _, name := range append(creds, "last-endpoint.json", "endpoint-pool.json") {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s 应已删除，err=%v", name, err)
		}
	}

	// 重置后的下一次连接输入必须是空串：带取消的 ctx 走注册会失败，而不是
	// 把旧账号原样返回。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw, err := warp.LoadOrRegisterAccount(ctx, b.accountPath(), b.accountJSON, func(string) {})
	if err == nil {
		t.Fatalf("重置后应按「重新注册」处理并失败，却成功返回 %q", raw)
	}
	if raw != "" {
		t.Fatalf("重置后不该复用旧账号：%q", raw)
	}
}

func TestSnapshotCarriesResetAndLocalFailureSignals(t *testing.T) {
	s := Snapshot{
		AccountReset:        true,
		AccountResetCount:   2,
		LocalSessionFailure: true,
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		`"accountReset":true`,
		`"accountResetCount":2`,
		`"localSessionFailure":true`,
	} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("Snapshot JSON 缺 %s：%s", key, raw)
		}
	}
}

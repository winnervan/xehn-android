package subout

import (
	"testing"
	"time"
)

// TestConfigFingerprintDistinguishesReloads 钉住「指纹必须区分真正的配置变更」。
//
// 这些用例不是形式主义：指纹太松（比如只比前后几行）会把「换了出口节点」当成
// 同一份配置而跳过替换，界面就会停在上一轮的出口上；指纹太严（比如带时间戳）
// 则等于没去重，每次 Start 仍然整份替换、把链路掐断。
func TestConfigFingerprintDistinguishesReloads(t *testing.T) {
	base := "proxies:\n  - {name: warp-base, type: wireguard}\n"
	if configFingerprint(base) != configFingerprint(base) {
		t.Fatal("同一段配置两次计算的指纹不一致（指纹必须稳定）")
	}

	cases := []struct{ name, a, b string }{
		{"换端点", "endpoint: 8.6.112.1:2408", "endpoint: 8.6.112.2:2408"},
		{"换出口名", "name: openvpn-exit~1", "name: openvpn-exit~2"},
		{"换 tun fd", "file-descriptor: 171", "file-descriptor: 198"},
		{"换 keepalive", "persistent-keepalive: 10", "persistent-keepalive: 25"},
		{"多一个空格", "port: 7890", "port: 7890 "},
	}
	for _, c := range cases {
		if configFingerprint(c.a) == configFingerprint(c.b) {
			t.Fatalf("%s：两份不同的配置算出了同一指纹，去重会跳过真正的变更", c.name)
		}
	}
}

// TestSkipIdenticalReload 钉住「只有内核在跑 + 有生效记录 + 指纹相同」才跳过。
func TestSkipIdenticalReload(t *testing.T) {
	fp := configFingerprint("a")
	other := configFingerprint("b")

	if !skipIdenticalReload(true, true, fp, fp) {
		t.Fatal("内核在跑、指纹相同却不跳过：会白付一次「重建全部出站」的代价")
	}
	if skipIdenticalReload(true, true, fp, other) {
		t.Fatal("指纹不同却跳过：真正的配置变更会被吞掉，界面停在旧出口")
	}
	if skipIdenticalReload(false, true, fp, fp) {
		t.Fatal("内核没在跑却跳过：这一次 Start 会把内核留在「没起来」的状态")
	}
	if skipIdenticalReload(true, false, fp, fp) {
		t.Fatal("没有生效记录却跳过：进程刚启动时会把第一次 Start 吞掉")
	}
}

// TestProtectWindowBounds 钉住保护期的边界语义（含「零值 = 不保护」）。
//
// 零值必须表示「不保护」：Stop / NewAttempt 之后要立刻允许替换，不能因为
// 时间比较写反了而把内核永久锁死（那会变成「点连接没反应」）。
func TestProtectWindowBounds(t *testing.T) {
	now := time.Now()
	if withinProtectWindow(now, time.Time{}) {
		t.Fatal("零值被当成保护期：Stop 之后再也装不进任何配置")
	}
	if !withinProtectWindow(now, now.Add(egressProtectWindow)) {
		t.Fatal("保护期内的请求没被拦下：连上后 2–4 秒的整份替换还会发生")
	}
	if withinProtectWindow(now, now.Add(-time.Second)) {
		t.Fatal("保护期已过却仍在拦截：用户切配置会没有任何反应")
	}
	if egressProtectWindow <= 0 || egressProtectWindow > 60*time.Second {
		t.Fatalf("保护期 %v 不合理：要覆盖连上后的头几秒，又不能让切换配置长时间失效",
			egressProtectWindow)
	}
	// 指向文件的调用点日志要有文件名:行号，不能是空串/纯问号。
	if c := startCaller(); c == "" {
		t.Fatal("startCaller 返回空串，日志里将无法定位替换来源")
	}
}

// TestProtectBlocksReloadIgnoresRunning 钉住 0.2.156 的真机根因：
//
// 保护期**不能**依赖「内核正在跑」这个条件。0.2.155 就是这么写的，于是
// 「先 Stop 再 Start」直接绕过保护期 —— 真机日志里保护期的日志一次没出现，
// 而 `Closing outdated proxy [warp-base]` 照旧在连上后几秒出现，把刚验证过的
// 出口连设备一起关掉，测速紧接着 `Unable to resolve host "speed.cloudflare.com"`。
func TestProtectBlocksReloadIgnoresRunning(t *testing.T) {
	now := time.Now()
	until := now.Add(egressProtectWindow)
	applied := configFingerprint("a")
	next := configFingerprint("b")

	if !protectBlocksReload(now, until, applied, next) {
		t.Fatal("保护期内换一份不同的配置却没被挡：连上后几秒又会被整份替换")
	}
	if protectBlocksReload(now, until, applied, applied) {
		t.Fatal("同一份配置被挡：应当由指纹去重放行（不能把保护期当万能拦截）")
	}
	if protectBlocksReload(now, now.Add(-time.Second), applied, next) {
		t.Fatal("保护期已过仍在拦截：用户切配置会没有反应")
	}
	if protectBlocksReload(now, time.Time{}, applied, next) {
		t.Fatal("零值被当成保护期：Stop / NewAttempt 之后再也装不进配置")
	}
	// Stop 之后的状态：hasApplied=false、appliedFP 是零值，窗口还没过。
	// 这时来一份新配置也必须被挡 —— 这正是「先 Stop 再 Start」绕道的情形。
	if !protectBlocksReload(now, until, [32]byte{}, next) {
		t.Fatal("Stop 之后再 Start 能绕过保护期：重启式重配会掐断刚建立的链路")
	}
}

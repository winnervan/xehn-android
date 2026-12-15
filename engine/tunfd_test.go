//go:build !windows

package engine

import (
	"os"
	"syscall"
	"testing"
)

// TestDupTunFDAvoidingSkipsBusyNumber 钉住 0.2.201 的修复：「新 dup 出来的号
// 必须严格大于上一轮内核用的号」。
//
// 真机两份日志 7 个样本的相关性是 100%：凡是撞号的那一轮，mihomo 启动日志里
// `[TUN] use tun name tun0 for fd N` 和 `[Tun adapter listening` 两行一起消失，
// 之后系统 tun 就是黑洞（出口经 mixed-port 能跑 1053 KB/s，tun 连 1.1.1.1:443
// 都过不去）。机制是旧内核收尾时 close 它自己那个号，而 dup 恰好复用了同一个号。
func TestDupTunFDAvoidingSkipsBusyNumber(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("打开 %s 失败: %v", os.DevNull, err)
	}
	defer f.Close()
	src := int(f.Fd())

	// ⓪ 先证明这个 bug 是真的：普通 dup 拿到 N，关掉，再 dup 还是 N。
	//    旧内核收尾 close 的就是这个 N —— 而我们新 fd 已经占了它。
	n1, err0 := dupTunFD(src)
	if err0 != nil {
		t.Fatalf("普通 dup 失败: %v", err0)
	}
	closeTunFD(n1)
	n2, err0b := dupTunFD(src)
	if err0b != nil {
		t.Fatalf("普通 dup 失败: %v", err0b)
	}
	if n2 != n1 {
		t.Logf("普通 dup 这轮没复用号（%d → %d），环境差异，不影响下面的避号断言", n1, n2)
	}
	closeTunFD(n2)

	// ① 不指定 avoid：就是普通 dup，号可能重复。
	plain, err := dupTunFDAvoiding(src, 0)
	if err != nil {
		t.Fatalf("避免模式关闭时 dup 失败: %v", err)
	}
	closeTunFD(plain)

	// ② 指定 avoid = 刚拿到的号本身：新号必须 ≠ avoid，且 > avoid。
	busy, err := dupTunFDAvoiding(src, 0)
	if err != nil {
		t.Fatalf("dup 失败: %v", err)
	}
	defer closeTunFD(busy)

	got, err := dupTunFDAvoiding(src, busy)
	if err != nil {
		t.Fatalf("避开 %d 时 dup 失败: %v", busy, err)
	}
	defer closeTunFD(got)
	if got == busy {
		t.Fatalf("新 fd %d 撞上了要避开的号：旧内核收尾会把它关掉，sing-tun 建不起 tun", got)
	}
	if got <= busy {
		t.Fatalf("新 fd %d 没有大于要避开的 %d（F_DUPFD 的 min 没生效）", got, busy)
	}

	// ③ 两个号都必须是能用的真 fd（避免模式不能把 fd 弄坏）。
	for _, fd := range []int{busy, got} {
		if serr := syscall.Fstat(fd, &syscall.Stat_t{}); serr != nil {
			t.Fatalf("fd %d 已失效: %v", fd, serr)
		}
	}
}

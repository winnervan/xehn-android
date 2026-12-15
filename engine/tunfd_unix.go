//go:build !windows

package engine

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// dupTunFD 用**裸 dup(2)**复制一份 tun fd，交给会自己 close 它的消费者。
//
// 为什么必须 dup、而且必须是裸 syscall（2026-11-25 真机 SIGABRT，tombstone 原文）：
//
//	Jcom.xiaohe.vpn  SIGABRT  fdsan: failed to exchange ownership of file
//	descriptor: fd 190 is owned by ParcelFileDescriptor 0xf07198a, was
//	expected to be unowned
//
// 订阅模式把 VpnService 的 tun fd 直接交给内嵌 mihomo，而 mihomo 的 sing-tun
// 把它当自己的 fd（`Stop()` 时 `listener.Close()` 直接 close）。那个 fd 号同时
// 归 Kotlin 的 ParcelFileDescriptor 所有并带 fdsan owner tag；内核把号回收复用
// 之后，下一次 ParcelFileDescriptor 操作就会撞上「这个号已经有主」→ abort。
//
// dup(2) 出来的新 fd 号**没有 owner tag**：内核关它不会留下脏标记，之后这个号
// 被复用也不会再触发 fdsan。所以必须走 syscall.Dup，而不是先包成
// ParcelFileDescriptor 再 detachFd（那条路会把 tag 留在号上 —— 0.2.7x 之前的
// 「detachFd + Go 关」就是这么把 fdsan 撞出来的）。
func dupTunFD(fd int) (int, error) {
	return syscall.Dup(fd)
}

// dupTunFDAvoiding 复制 tun fd，但**保证结果不等于 avoid**（avoid<=0 时等同 dupTunFD）。
//
// 起因是 0.2.200 真机日志里一条 100% 吻合的规律（两份日志 7 个样本全中）：
//
//	轮次  dup→fd  上一个内核的 tun fd  撞号  [TUN] Tun adapter listening  结果
//	0.2.199-r1   5   —                 否    有                          通
//	0.2.199-r2   5   5                 **是** **无**                      死
//	0.2.199-r3a  168 5                 否    有                          通
//	0.2.199-r3b  168 168               **是** **无**                      死
//	0.2.200-r1   5   —                 否    有                          通
//	0.2.200-r2   147 5                 否    有                          通（慢）
//	0.2.200-r3   147 147               **是** **无**                      死
//
// 撞号时 mihomo 的启动日志里 `[TUN] use tun name tun0 for fd N` 和
// `[TUN] Tun adapter listening at:` **两行一起消失**（不是被限流吃掉：同一位置
// 前后都没有「上一秒省略」标记），之后系统 tun 就是个黑洞 —— 出口经 mixed-port
// 能跑 1053 KB/s，而 tun 连 1.1.1.1:443 这种字面 IP 都过不去，用户流量全丢。
//
// 机制是**双主 close**：`subout.Stop()` 里 `executor.Shutdown()` 返回后，旧内核
// 的 goroutine 还在跑（真机日志里停止之后仍有 `[WG](warp-base) Sending keepalive`
// 一直打到下一轮启动），它收尾时 close 自己那个 tun fd。而 dup 挑的是**当前最小的
// 空闲号**，正好就是旧内核刚释放/即将释放的那个号 —— 于是我们新拿到的 fd 被旧内核
// 的收尾关掉，sing-tun 拿不到有效 fd，TUN 适配器根本没建起来。
//
// 解法就是让新 fd 号严格大于旧内核那个号：F_DUPFD 的最小值参数能让内核从 >= min
// 里挑，天然避开 0..avoid 这一整段（撞号只可能发生在低号段被复用的地方）。
func dupTunFDAvoiding(fd, avoid int) (int, error) {
	if avoid <= 0 {
		return syscall.Dup(fd)
	}
	// 上限防 fd 号无界增长：每次重连都从 avoid+1 起挑，单次递增 1，4096 足够用
	// （Android 默认 RLIMIT_NOFILE 32768）。
	min := avoid + 1
	if min > 4096 {
		min = 4096
	}
	return unix.FcntlInt(uintptr(fd), unix.F_DUPFD, min)
}

// closeTunFD 关闭 dupTunFD 复制出来的副本（只在「内核没接管」时才由我们关）。
func closeTunFD(fd int) {
	if fd > 0 {
		_ = syscall.Close(fd)
	}
}

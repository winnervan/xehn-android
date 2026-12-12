package warp

import (
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// protectOK / protectFail 统计「创建 socket 那一刻把它排除出 VPN」这件事的成败。
//
// 为什么必须数（0.2.159）：VpnService.protect 返回 false 时以前是**彻底静默**的。
// 而它的失败形态特别隐蔽 —— socket 照样能连、能握手、能跑几秒（那时系统 tun 还没
// 把这条流抓走），等你发现时看到的是「握手成功、之后一个字节都收不到」。真机上
// 前置 wireguard 那种「keepalive 有去无回、每 15 秒重握手」正是这一类的典型外观，
// 所以这两个计数是排除/确认「自环进 tun」的唯一硬证据。
var (
	protectOK   atomic.Uint64
	protectFail atomic.Uint64
	protectWhy  atomic.Value // string：第一次失败时的地址，便于定位是哪条出站
)

// ProtectStats 返回（已排除出 VPN 的 socket 数，排除失败的 socket 数，首次失败地址）。
func ProtectStats() (ok, fail uint64, why string) {
	s, _ := protectWhy.Load().(string)
	return protectOK.Load(), protectFail.Load(), s
}

// noteProtect 记一次保护结果；失败时把地址留一份（只留第一次，够定位就行）。
func noteProtect(protected bool, address string) {
	if protected {
		protectOK.Add(1)
		return
	}
	if n := protectFail.Add(1); n == 1 && address != "" {
		protectWhy.Store(address)
	}
}

func shouldProtectAddress(address string) bool {
	if address != "" {
		if host, _, err := net.SplitHostPort(address); err == nil {
			if ip := net.ParseIP(strings.TrimSpace(host)); ip != nil && ip.IsLoopback() {
				return false
			}
		}
	}
	return true
}

// ProtectControl 适配 net.ListenConfig.Control / mihomo DefaultSocketHook 签名，
// 让所有非回环 socket 在创建那一刻就被 VpnService.protect 排除出系统 VPN。
// 回环地址（127.0.0.1 / ::1）跳过 protect，确保本地代理与内核 API 不受影响。
func ProtectControl(_, address string, c syscall.RawConn) error {
	if !shouldProtectAddress(address) {
		return nil
	}
	return protectControl(c, address)
}

func protectControlFn(network, address string, c syscall.RawConn) error {
	return ProtectControl(network, address, c)
}

// socketProtector keeps one socket out of the VPN.
//
// It is the single most important Android-specific hook in this package: with
// the system VPN up, every packet the phone sends is routed into our own tun,
// including the encrypted UDP the tunnel uses to reach Cloudflare. Without
// exclude-the-tunnel-socket (VpnService.protect) the tunnel swallows its own
// transport and nothing can ever pass - the phone shows the VPN key, the app
// shows "connected", and no page loads.
//
// The engine injects the Android implementation; on desktop it stays nil and
// every call is a no-op.
type socketProtector interface {
	Protect(fd int) bool
}

var (
	protectMu sync.RWMutex
	protector socketProtector
)

// SetProtector installs (or with nil clears) the platform hook.
//
// Exported for the engine package, which adapts its gomobile-bound Protector
// interface to this one. The parameter type stays unexported on purpose: nothing
// outside this package should be able to name it, and Go lets a caller pass any
// value that satisfies it without naming it.
func SetProtector(p socketProtector) {
	protectMu.Lock()
	protector = p
	protectMu.Unlock()
}

func currentProtector() socketProtector {
	protectMu.RLock()
	defer protectMu.RUnlock()
	return protector
}

// ProtectedDialer returns a dialer whose every socket is excluded from the
// system VPN via VpnService.protect (a plain dialer on desktop). Subscription
// mode uses it to fetch subscription URLs while the VPN is already up: without
// protect the request would be routed straight back into our own tun.
func ProtectedDialer() *net.Dialer {
	return &net.Dialer{Timeout: 30 * time.Second, Control: protectControlFn}
}

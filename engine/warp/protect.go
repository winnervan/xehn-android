package warp

import (
	"net"
	"strconv"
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

// ProtectClassStats 是按地址类别分开的成功/失败计数。
type ProtectClassStats struct {
	OK   uint64
	Fail uint64
}

// ProtectSnapshot 是某一刻保护统计的快照，ByClass 按地址类别分。
type ProtectSnapshot struct {
	OK        uint64
	Fail      uint64
	FirstFail string
	LastFail  string
	ByClass   map[string]ProtectClassStats
}

var (
	protectClassMu   sync.Mutex
	protectOKClass   = map[string]uint64{}
	protectFailClass = map[string]uint64{}
	protectLastWhy   string
)

// classifyProtectAddress 按 address 的形态分类（不做 DNS 解析，纯字符串/字面 IP）：
//
//	"dial_target" 带端口的目标地址 / 字面 IP
//	"local_bind"  0.0.0.0:0、[::]:0、:0 这类本地绑定
//	"loopback"    127.0.0.1 / ::1（正常会被 shouldProtectAddress 跳过）
//	"unknown"     空串 / 解析失败
func classifyProtectAddress(address string) string {
	if address == "" {
		return "unknown"
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		if ip := net.ParseIP(address); ip != nil {
			if ip.IsUnspecified() {
				return "local_bind"
			}
			if ip.IsLoopback() {
				return "loopback"
			}
			return "dial_target"
		}
		return "unknown"
	}
	if host == "" {
		// ":0" / ":port" 这类没有主机的写法只可能来自本地监听。
		return "local_bind"
	}
	p, perr := strconv.Atoi(port)
	if perr != nil || p < 0 || p > 65535 {
		return "unknown"
	}
	if p == 0 {
		return "local_bind"
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsUnspecified() {
			return "local_bind"
		}
		if ip.IsLoopback() {
			return "loopback"
		}
	}
	return "dial_target"
}

// ProtectStats 返回（已排除出 VPN 的 socket 数，排除失败的 socket 数，首次失败地址）。
func ProtectStats() (ok, fail uint64, why string) {
	snap := ProtectStatsSnapshot()
	return snap.OK, snap.Fail, snap.FirstFail
}

// ProtectStatsSnapshot 取一份完整快照（累计数 + 首次/最近失败地址 + 分类计数）。
func ProtectStatsSnapshot() ProtectSnapshot {
	snap := ProtectSnapshot{
		OK:   protectOK.Load(),
		Fail: protectFail.Load(),
	}
	if v := protectWhy.Load(); v != nil {
		snap.FirstFail, _ = v.(string)
	}
	protectClassMu.Lock()
	snap.LastFail = protectLastWhy
	snap.ByClass = make(map[string]ProtectClassStats, len(protectOKClass)+len(protectFailClass))
	for k, v := range protectOKClass {
		c := snap.ByClass[k]
		c.OK = v
		snap.ByClass[k] = c
	}
	for k, v := range protectFailClass {
		c := snap.ByClass[k]
		c.Fail = v
		snap.ByClass[k] = c
	}
	protectClassMu.Unlock()
	return snap
}

// resetProtectStatsForTest 重置进程级统计，仅测试使用，避免用例互相污染。
func resetProtectStatsForTest() {
	protectOK.Store(0)
	protectFail.Store(0)
	protectWhy = atomic.Value{}
	protectClassMu.Lock()
	protectOKClass = map[string]uint64{}
	protectFailClass = map[string]uint64{}
	protectLastWhy = ""
	protectClassMu.Unlock()
}

// noteProtect 记一次保护结果；失败时把地址留一份（只留第一次，够定位就行）。
func noteProtect(protected bool, address string) {
	class := classifyProtectAddress(address)
	if protected {
		protectOK.Add(1)
		protectClassMu.Lock()
		protectOKClass[class]++
		protectClassMu.Unlock()
		return
	}
	if n := protectFail.Add(1); n == 1 && address != "" {
		protectWhy.Store(address)
	}
	protectClassMu.Lock()
	protectFailClass[class]++
	if address != "" {
		protectLastWhy = address
	}
	protectClassMu.Unlock()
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

// Package subout 内嵌 mihomo 内核，实现「订阅出口」。
//
// 结构（与电脑版完全同构）：
//
//	应用 → 系统 tun(fd) → mihomo(tun 入站) → 订阅节点 outbound
//	                                          └─ dialer-proxy: warp-bridge（本地 SOCKS5）
//	                                               └─ 本引擎的 WARP netstack → 节点
//
// 为什么用「本地 SOCKS5 桥」而不是给 mihomo 注册自定义 outbound：
// mihomo 的 adapter.ParseProxy 是固定 switch，没有对外注册扩展点；而一个
// 127.0.0.1 的 socks5 出站它原生支持，且这个 SOCKS 正好可以复用本引擎已有的
// 「socksPath → WARP netstack」能力（Psiphon 出口就是这么链的）。
// 于是「WARP 前置 → 订阅节点」这件事不用改 mihomo 一行代码。
package subout

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/metacubex/mihomo/component/dialer"
	"github.com/metacubex/mihomo/hub"
	"github.com/metacubex/mihomo/hub/executor"
	"github.com/metacubex/mihomo/log"
)

// SetSocketHook 注册（或传入 nil 清空）mihomo 内核底层创建非回环出站 socket 的保护钩子
// （在 Android 上接入 VpnService.protect），使内置 wireguard 等出站在进程不被排除出 VPN 时
// 也能安全绕开系统 tun，不再「自己抓自己」。
func SetSocketHook(fn func(network, address string, c syscall.RawConn) error) {
	if fn == nil {
		dialer.DefaultSocketHook = nil
		return
	}
	dialer.DefaultSocketHook = dialer.SocketControl(fn)
}

var (
	mu      sync.Mutex
	running bool
	logOnce sync.Once
	logf    atomic.Value // func(string)
)

// SetLogf 注册日志回调（引擎把它接到 UI 日志）。
//
// 必须接：mihomo 的错误全靠它的 logger 输出（tun 起不来、节点连不上都不返回 error，
// ApplyConfig 是 void）。没有这一层，用户看到的就是「日志全绿、网络不通」。
func SetLogf(f func(string)) { logf.Store(f) }

func startLogPump() {
	logOnce.Do(func() {
		sub := log.Subscribe()
		go func() {
			for ev := range sub {
				f, _ := logf.Load().(func(string))
				if f == nil {
					continue
				}
				f("[mihomo] " + ev.Payload)
			}
		}()
	})
}

// Start 用一段完整的 mihomo 配置启动内核；重复调用等于热重载。
//
// yamlText 由本包的上层（engine）生成：proxies/proxy-groups/tun/rules 全在里面。
// tun 用 `file-descriptor` 接上层建好的 fd，内核不再自己建网卡。
func Start(yamlText string) error {
	mu.Lock()
	defer mu.Unlock()
	// 订阅出口还在排障期：INFO 才能看到 tun 启动、节点拨号、DNS 这些关键行。
	// 接进 UI 日志后由用户按需查看，不会刷屏。
	startLogPump()
	log.SetLevel(log.INFO)
	cfg, err := executor.ParseWithBytes([]byte(yamlText))
	if err != nil {
		return fmt.Errorf("配置解析失败: %w", err)
	}
	// **内核已经在跑时再 ApplyConfig，会把整份配置替换掉** —— mihomo 对每个被换掉的
	// 出站都打一行 `Closing outdated proxy [name]`，也就是说**正在建立的 openvpn 出口
	// 链路会被一起关闭**（真机：连上之后几秒内出现 `Closing outdated proxy [warp-base]`
	// + `[openvpn-exit~1]`，紧接着出口测速「Read timed out」、`tunnel_unreachable`）。
	//
	// 0.2.154 起把这件事记进日志并**带上调用点**：排查「谁在连上后又重配了一次」时，
	// 光看现象永远猜不到调用方。这条只在「替换」时出现，正常连接不会刷屏。
	if running {
		caller := "?"
		if _, file, line, ok := runtime.Caller(1); ok {
			if i := strings.LastIndexByte(file, '/'); i >= 0 {
				file = file[i+1:]
			}
			caller = fmt.Sprintf("%s:%d", file, line)
		}
		// mihomo 的 log 包只有 Infoln/Warnln/...（没有 Warnf），它们的 format 形参
		// 其实是 Printf 风格，多传参数没问题。
		log.Warnln("[内核] 已在运行，本次 Start 会整份替换配置（已建立的出口链路会被关闭）：%s", caller)
	}
	// **必须用 hub.ApplyConfig，不能用 executor.ApplyConfig**（2026-11-21 真机根因）：
	// executor 的版本注释写明 "dispatch configure to all parts **without
	// ExternalController**" —— 它不启动 REST 控制器，于是 /proxies/{name}/delay、
	// /group/{name}/delay 全部 connection refused。表现就是节点延迟测试
	// 0 个响应（日志里也永远没有 `RESTful API listening` 那一行）。
	// hub.ApplyConfig = applyRoute（route.ReCreateServer，启动 API）+ executor.ApplyConfig。
	hub.ApplyConfig(cfg)
	running = true
	return nil
}

// Stop 关掉内核。tun fd 的所有权在 Kotlin 侧（VpnService），这里只管内核。
func Stop() {
	mu.Lock()
	defer mu.Unlock()
	if !running {
		return
	}
	executor.Shutdown()
	running = false
}

// Running 报告内核当前是否在跑。
func Running() bool {
	mu.Lock()
	defer mu.Unlock()
	return running
}

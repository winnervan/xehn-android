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
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/metacubex/mihomo/component/dialer"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/hub"
	"github.com/metacubex/mihomo/hub/executor"
	"github.com/metacubex/mihomo/log"
	"github.com/metacubex/mihomo/tunnel"
)

// DialProxy 经当前 mihomo 内核里的指定代理（如 openvpn-exit~3）拨一个 TCP
// 目标。用于已预热备选出口的吞吐测速：不重新握手，不影响当前在用的出口。
func DialProxy(ctx context.Context, proxyName, host string, port uint16) (net.Conn, error) {
	if proxyName == "" || host == "" || port == 0 {
		return nil, fmt.Errorf("代理测速参数不完整")
	}
	p, ok := tunnel.Proxies()[proxyName]
	if !ok {
		return nil, fmt.Errorf("内核里找不到出口 %s", proxyName)
	}
	c, err := p.DialContext(ctx, &C.Metadata{
		NetWork: C.TCP,
		Type:    C.HTTP,
		Host:    host,
		DstPort: port,
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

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

	// appliedFP 是**当前真正生效**的那份配置的指纹（sha256）。
	//
	// 每次 hub.ApplyConfig 成功写入。有了它，Start 才能回答一个以前回答不了的问题：
	// 「这次要装进去的东西，和现在跑着的是不是同一份？」—— 不是同一份才值得付
	// 「关掉所有出站、重建 wireguard 设备、重握手」的代价。
	appliedFP  [32]byte
	hasApplied bool

	// kernelGen 是 subout 内核成功 ApplyConfig 的次数（0.2.225，仅诊断）。
	// 与 warpBackend.kernelGen 各自独立：这里覆盖所有 Start（含临时内核/订阅），
	// 只用于「第 N 代停止/启动」时对照 goroutine 与 fd 数。
	kernelGen int

	// protectUntil 是**连接刚建立**后的替换保护期（见 ProtectEstablished）。
	//
	// 真机症状（0.2.150–0.2.154 一直在查）：连上之后 2–4 秒总有一次
	// `Closing outdated proxy [warp-base]` + `[openvpn-exit~x]`，刚验证过的出口
	// 立刻作废，紧接着测速 `Read timed out` / `tunnel_unreachable`。重配只可能来自
	// 又一次 subout.Start → hub.ApplyConfig，而代码里没有「连上后热升级」的显式
	// 逻辑，所以只能先把它挡在门口，同时把调用点打进日志（谁打的就藏不住了）。
	protectUntil time.Time
)

// proxyCloseWait 是 Stop 等待旧出站 Close() 返回的上限（0.2.226）。
//
// 做成变量是为了单测可以调短；生产固定 2s，避免某个出站的 Close 卡死后
// 把整个 Stop 拖成无界等待。
var proxyCloseWait = 2 * time.Second

// currentProxiesFn 返回当前 mihomo 配置里装载的 proxies（0.2.226）。
//
// C.Proxy 内嵌了 ProxyAdapter，Close() error 是接口的一部分，所以可以直接当
// io.Closer 用。单测会替换这个函数注入假出站，验证 Stop 真的逐个关闭它们。
var currentProxiesFn = func() []io.Closer {
	proxies := tunnel.Proxies()
	out := make([]io.Closer, 0, len(proxies))
	for _, p := range proxies {
		if p != nil {
			out = append(out, p)
		}
	}
	return out
}

// closeProxiesBounded 并发关闭 old proxies 并有界等待（0.2.226）。
//
// mihomo 的 executor.Shutdown() 只关 tun listener，不关 proxies；旧出站要等
// GC finalizer 才 Close()。那意味着旧 WG 设备/旧 UDP socket 会在下一次连接
// 期间继续存在（同一把私钥两条设备抢握手）。这里显式关，并给 2s 上限。
//
// 幂等性由出站自己的 Close 保证（autoCloseProxyAdapter 用 sync.Once）；
// 返回值是成功返回 nil 的 Close 数，仅用于日志/诊断。
func closeProxiesBounded(closers []io.Closer, timeout time.Duration) int {
	if len(closers) == 0 {
		return 0
	}
	if timeout <= 0 {
		timeout = proxyCloseWait
	}
	var completed atomic.Int32
	var wg sync.WaitGroup
	for _, c := range closers {
		if c == nil {
			continue
		}
		wg.Add(1)
		go func(c io.Closer) {
			defer wg.Done()
			defer func() { _ = recover() }()
			if err := c.Close(); err == nil {
				completed.Add(1)
			}
		}(c)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
	return int(completed.Load())
}

// egressProtectWindow 是「连接刚建立」的保护时长。
//
// 取 20 秒：足够覆盖「连上 → 补全出口 IP → 首次测速」这一段（真机上是 2–4 秒出问题），
// 又不至于让用户中途切换配置时被挡太久（且新一轮连接入口会主动解除，见 NewAttempt）。
const egressProtectWindow = 20 * time.Second

// configFingerprint 算配置文本的指纹。
//
// 用整段 YAML 而不是「解析后的结构」：本包的上层每次都会重新渲染 YAML，
// 端口、tun fd、路径都已经被写死在文里，逐字节比较才是最保守也最不会误判的规则
// （宁可多替换一次，也不要因为「看着差不多」而漏掉真正的变更）。
func configFingerprint(yamlText string) [32]byte {
	return sha256.Sum256([]byte(yamlText))
}

// skipIdenticalReload 报告「这次 Start 是否可以什么都不做」。
//
// 纯函数，便于用例钉住：只有「内核在跑 + 有记录 + 指纹相同」三个条件同时成立才跳过。
func skipIdenticalReload(running, hasApplied bool, prev, next [32]byte) bool {
	return running && hasApplied && prev == next
}

// withinProtectWindow 报告「当前时刻是否还处在连接刚建立的保护期里」。
func withinProtectWindow(now, until time.Time) bool {
	return !until.IsZero() && now.Before(until)
}

// protectBlocksReload 报告「这次 Start 是否必须被保护期挡下」。
//
// **刻意不看 running**（0.2.156 真机根因）：0.2.155 只在 `running && hasApplied`
// 时拦，于是「先 Stop 再 Start」这种重启写法直接绕过了保护期 —— 真机 0.2.155 日志里
// 保护期的两条新日志一次都没出现，而 `Closing outdated proxy [warp-base]` 照旧在
// 连上后几秒出现，紧接着 `[warp-base] Device closing` → tunnel 没了 →
// `Unable to resolve host "speed.cloudflare.com"`（测速直接失败）。
//
// 所以保护期只看两件事：**在窗口内** + **配置真的不一样**。
func protectBlocksReload(now, until time.Time, prev, next [32]byte) bool {
	return withinProtectWindow(now, until) && prev != next
}

// NewAttempt 由连接入口在**每次真正开始一轮连接**时调用。
//
// 它的唯一作用是解除上一轮留下的替换保护期：用户点一次连接，就必须允许那一轮把
// 内核整份换掉，否则保护期会变成「点连接没反应」。
func NewAttempt() {
	mu.Lock()
	defer mu.Unlock()
	protectUntil = time.Time{}
}

// ProtectEstablished 在**出口数据面已经验证通过**之后调用，进入替换保护期。
//
// 保护期内若有另一路 Start 想装一份不同的配置，Start 会拒绝并打日志（带调用点）。
// 同一份配置的重装本来就会被指纹去重跳过，所以保护期只对「真变更」生效。
func ProtectEstablished() {
	mu.Lock()
	defer mu.Unlock()
	protectUntil = time.Now().Add(egressProtectWindow)
}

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
	fp := configFingerprint(yamlText)
	// ① 同一份配置：什么都不做。
	//
	// 这不是「优化」而是**功能要求**：ApplyConfig 会关掉所有出站再重建，连前置
	// wireguard 设备都会重建 —— 于是连着的那条链路要重新握手，正在跑的中继全部
	// 作废。上层某些路径（节点刷新、界面状态同步）会带着「重新渲染过的同一份
	// YAML」再调一次 Start，以前每次都白付一遍代价。
	if skipIdenticalReload(running, hasApplied, appliedFP, fp) {
		log.Infoln("[内核] 配置与当前生效的一致，跳过整份替换（不重建出站）")
		return nil
	}
	// ② 连接刚建立：真变更也要挡在保护期外面。
	//
	// 见 ProtectEstablished 的说明：连上后 2–4 秒被整份替换，是出口「刚验证就死」
	// 的直接原因。挡下来并打出调用点，下一份日志就能指名道姓。
	if protectBlocksReload(time.Now(), protectUntil, appliedFP, fp) {
		log.Warnln("[内核] 保护期：忽略这次整份替换（配置变了但不许现在换）：%s", startCaller())
		return nil
	}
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
		log.Warnln("[内核] 已在运行，本次 Start 会整份替换配置（已建立的出口链路会被关闭）：%s", startCaller())
	}
	// **必须用 hub.ApplyConfig，不能用 executor.ApplyConfig**（2026-11-21 真机根因）：
	// executor 的版本注释写明 "dispatch configure to all parts **without
	// ExternalController**" —— 它不启动 REST 控制器，于是 /proxies/{name}/delay、
	// /group/{name}/delay 全部 connection refused。表现就是节点延迟测试
	// 0 个响应（日志里也永远没有 `RESTful API listening` 那一行）。
	// hub.ApplyConfig = applyRoute（route.ReCreateServer，启动 API）+ executor.ApplyConfig。
	hub.ApplyConfig(cfg)
	running = true
	// 生效了才记指纹：解析失败/被保护期挡下都不能污染它，否则下一次真变更会被
	// 误判成「同一份」而跳过。
	appliedFP = fp
	hasApplied = true
	kernelGen++
	emitKernelDiag("第 %d 代已应用", kernelGen)
	return nil
}

// emitKernelDiag 通过当前日志回调打一行内核生命周期诊断（0.2.225）。
//
// 只做诊断：记录代际、goroutine 数与 fd 数，用来观察旧代 worker 什么时候被 GC
// 回收。**刻意不在这里调用 runtime.GC() 或清空 proxies** —— 那会把一次日志
// 优化变成生产生命周期风险。
func emitKernelDiag(format string, args ...any) {
	f, _ := logf.Load().(func(string))
	if f == nil {
		return
	}
	f(fmt.Sprintf("[diag] 内核%s：goroutines=%d fd=%d", fmt.Sprintf(format, args...),
		runtime.NumGoroutine(), procFDCount()))
}

// procFDCount 数 /proc/self/fd；读不到返回 -1（不影响主流程）。
func procFDCount() int {
	d, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(d)
}

// startCaller 返回调用 Start 的文件:行（日志里用来点名「谁又重配了一次」）。
func startCaller() string {
	// Caller(2) = Start 的调用者（本函数 <- Start <- 调用者）。
	if _, file, line, ok := runtime.Caller(2); ok {
		if i := strings.LastIndexByte(file, '/'); i >= 0 {
			file = file[i+1:]
		}
		return fmt.Sprintf("%s:%d", file, line)
	}
	return "?"
}

// Stop 关掉内核。tun fd 的所有权在 Kotlin 侧（VpnService），这里只管内核。
func Stop() {
	StopBefore(time.Time{})
}

// StopBefore 仍持锁完成退出，网络连接失败时不能在剩余预算之外再等 2s。
func StopBefore(deadline time.Time) {
	mu.Lock()
	defer mu.Unlock()
	if !running {
		// 即使内核没在跑，也要把回调换掉：上一次失败/已停的内核可能还留着
		// 旧回调，退场日志会继续被送进当前会话（0.2.224）。
		SetLogf(func(string) {})
		return
	}
	executor.Shutdown()
	// 0.2.226：显式关闭旧出站，不再只等 GC finalizer。
	wait := proxyCloseWait
	if !deadline.IsZero() {
		if left := time.Until(deadline); left < wait {
			wait = left
			if wait <= 0 {
				wait = time.Nanosecond // 非正值会触发默认 2s
			}
		}
	}
	if n := closeProxiesBounded(currentProxiesFn(), wait); n > 0 {
		log.Infoln("[内核] 已显式关闭旧出站 %d 个", n)
	}
	// 0.2.225：停止后立刻记一次代际 + goroutine/fd，便于和下一次 Start 的代际
	// 行对照，观察旧 worker 何时被 GC 回收。只记录，不触发 GC、不清 proxies。
	emitKernelDiag("第 %d 代停止（旧 worker 待 GC 回收）", kernelGen)
	running = false
	// 下次 Start 是新的一份配置，不能和上一份比指纹。
	hasApplied = false
	appliedFP = [32]byte{}
	// **protectUntil 故意不清**（0.2.156）：保护期必须挡得住「先 Stop 再 Start」
	// 这种重启写法，否则等于没设防。解除保护只有一个入口：NewAttempt()，
	// 它由三个连接入口（connectNativeOpenVPNWARPMode / StartSubMode /
	// Engine.SetSubExit）显式调用 —— 用户点连接就一定能换配置。
	//
	// **0.2.224：解绑 mihomo 日志回调。**
	//
	// executor.Shutdown() 只清理 listener 并打一行 `Mihomo shutting down`，WG /
	// OpenVPN worker 与旧出站不会立刻停：真机 0.2.223 断开后仍不断输出
	// `[WG](warp-base) Sending keepalive` 等退场日志。回调是现取的，所以这些行
	// 会被送进当前会话、看起来像「断开后还有流量」。Stop 之后换成空函数（不是
	// nil，避免调用方 nil panic）；下一次 Start 前调用方会重新 SetLogf。
	SetLogf(func(string) {})
}

// Running 报告内核当前是否在跑。
func Running() bool {
	mu.Lock()
	defer mu.Unlock()
	return running
}

package engine

// WARP 模式 + OpenVPN 出口的原生实现（0.2.93）。
//
// 与订阅模式的区别只有「前置是谁」：
//
//	订阅模式 + OpenVPN
//	  系统 tun → mihomo(tun 入站) → openvpn 出站
//	              └─ dialer-proxy: 订阅节点组 → 订阅节点 → 物理网卡
//
//	WARP 模式 + OpenVPN
//	  系统 tun → mihomo(tun 入站) → openvpn 出站
//	              └─ dialer-proxy: warp-bridge(本地 SOCKS) → 本引擎 WARP netstack
//
// 出口出站本身是同一个东西（mihomo 的 `type: openvpn`），参数口径也完全一样
// （都走 nativeOpenVPNProxy）。所以这里只需要把「前置」换成 warp-bridge，
// 不需要第二套渲染逻辑。
//
// **为什么这条路要一起改**：0.2.92 只改了订阅模式，WARP 模式仍然是自研包泵
// （warp.DialOpenVPN）。用户的要求是「完整原生」，不能一半原生一半自研 ——
// 两条路的数据面不同，同一个「用一下就断」的问题会在 WARP 模式下继续存在，
// 而且日志里两种行为的成因互相干扰，没法判断。
//
// 前置 SOCKS 的差别（重要，别写成一样的）：
//
//	warp-bridge 只支持 TCP（udp: false）。而 OpenVPN 的 udp 传输要发 UDP 包。
//	所以这里**必须**用 proto tcp 的出口，或者让 UDP 回落到 TCP 承载 —— 见
//	nativeOpenVPNProxy 对 proto 的处理。若节点只提供 udp，则它无法经
//	warp-bridge 拨出（SOCKS5 UDP ASSOCIATE 不被支持），必须在候选里跳过。
//
// 这不是新问题：老路径同样把 UnderlaySocks 指向这个 SOCKS，而
// warp.DialOpenVPN 只在 TCP 上跑 OpenVPN（UnderlayProto: "subscription"）。
// 区别是老路径把 OpenVPN 自己的传输也塞进 SOCKS 的 TCP 流；原生出站是让
// mihomo 用 dialer-proxy 拨，所以 udp 节点在这里就是不可用的，必须显式过滤。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

// nativeWARPOpenVPNReady 是 WARP 模式原生出口的启动结果。
type nativeWARPOpenVPNReady struct {
	// Session 保留给上层做「出口信息 / 断开」等收尾。原生路径下它只有元数据，
	// 真正的隧道在内核里。
	ExitIP   string
	Country  string
	Endpoint string
	NodeID   string
}

// buildWARPOpenVPNEgress 从候选里挑出可用的节点，渲染出口。
//
// 0.2.98 起不再按传输协议过滤：桥实现了 SOCKS5 UDP ASSOCIATE
// （warp/socks_udp.go），udp 传输的节点也能经它拨出。以前只放行 tcp，
// 而 VPN Gate 绝大多数节点是 udp，22 个同国候选只剩 1 个 —— 那个拨不通
// 就整次连接失败。
func (b *warpBackend) buildWARPOpenVPNEgress(
	ids []string, bridgeAddr string, frontMTU int, report func(string),
) (*nativeEgressCandidates, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("OpenVPN 出口已开启，但没有可用的节点配置")
	}
	capMTU := nativeOpenVPNMTUFor(frontMTU)
	want := 1 + nativeEgressAltCount
	var lastErr error
	// 0.2.239：先解析**所有**可用候选，再按「要不要优先 TCP」排序，最后才截断到
	// want 个（与原生路径 buildNativeOpenVPNEgress 同一套。0.2.189 的 TCP 回退
	// 重排只加在原生路径上，WARP 桥路径一直是一边解析一边收工 —— UDP 被限速或
	// 拦截时，TCP 中继永远进不了候选名额，没法靠 TCP 自救）。
	parsed := make([]egressCandidate, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		seen[id] = true
		raw := b.VPNGateNodeConfig(id)
		if raw == "" {
			report(fmt.Sprintf("节点 %s 的配置不在缓存里，跳过", id))
			continue
		}
		cfg, err := warp.ParseOpenVPNConfig(raw)
		if err != nil {
			lastErr = fmt.Errorf("节点 %s 的配置无法解析: %w", id, err)
			report(lastErr.Error())
			continue
		}
		if _, err := nativeOpenVPNProxy(cfg, capMTU); err != nil {
			lastErr = fmt.Errorf("节点 %s 不能作为原生出口: %w", id, err)
			report(lastErr.Error())
			continue
		}
		parsed = append(parsed, egressCandidate{id: id, cfg: cfg})
	}
	// 0.2.234：App 交来的同国候选可能不足 16 个。渲染不足时从节点池补满，
	// 同国优先、不够再跨区（跨区数量在日志里写明）；补进来的节点走同一套
	// 解析 + 原生出口校验，不把无效配置塞进预热。
	if len(parsed) < want {
		country := b.openvpnCountryLocked()
		before := len(parsed)
		sameAdded := 0
		for _, n := range b.egressTopUpPool(country, seen) {
			if len(parsed) >= want {
				break
			}
			if seen[n.ID] {
				continue
			}
			seen[n.ID] = true
			cfg, err := warp.ParseOpenVPNConfig(n.Config)
			if err != nil {
				lastErr = fmt.Errorf("节点池节点 %s 的配置无法解析: %w", n.ID, err)
				report(lastErr.Error())
				continue
			}
			if _, err := nativeOpenVPNProxy(cfg, capMTU); err != nil {
				lastErr = fmt.Errorf("节点池节点 %s 不能作为原生出口: %w", n.ID, err)
				report(lastErr.Error())
				continue
			}
			parsed = append(parsed, egressCandidate{id: n.ID, cfg: cfg})
			if country != "" && strings.EqualFold(n.CC, country) {
				sameAdded++
			}
		}
		if added := len(parsed) - before; added > 0 {
			report(fmt.Sprintf(
				"OpenVPN 出口：渲染候选 %d 个不足 %d，从节点池补入 %d 个（同国 %d，跨区 %d），共 %d 个",
				before, want, added, sameAdded, added-sameAdded, len(parsed)))
		}
		if len(parsed) < want {
			report(fmt.Sprintf(
				"OpenVPN 出口：节点池补位后有效候选仍不足 %d 个（当前 %d 个）",
				want, len(parsed)))
		}
	}
	// 上一轮全灭 → 本轮优先 TCP 传输（0.2.189 原生路径，0.2.239 补到本路径）。
	parsed = orderCandidatesByProto(parsed, b.tcpFallbackWanted())
	cfgs := make([]warp.OpenVPNConfig, 0, want)
	nodeIDs := make([]string, 0, want)
	for _, c := range parsed {
		if len(cfgs) >= want {
			break
		}
		cfgs = append(cfgs, c.cfg)
		nodeIDs = append(nodeIDs, c.id)
	}
	if len(cfgs) == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("候选节点里没有一份可用的 .ovpn 配置")
		}
		return nil, lastErr
	}
	tcpN, udpN := 0, 0
	for _, c := range cfgs {
		if normalizeOVPNProto(c.Proto) == "tcp" {
			tcpN++
		} else {
			udpN++
		}
	}
	report(fmt.Sprintf("WARP 前置候选：%d 个 tcp + %d 个 udp（桥已支持 UDP ASSOCIATE）",
		tcpN, udpN))

	reportOpenVPNMTU(frontMTU, capMTU, cfgs[0].Proto, report)
	spec, err := nativeOpenVPNEgressWithAlts(cfgs[0], cfgs[1:], false, frontMTU)
	if err != nil {
		return nil, err
	}
	return &nativeEgressCandidates{Spec: spec, NodeIDs: nodeIDs}, nil
}

// normalizeOVPNProto 归一化 OpenVPN 的传输协议名（复用 warp.NormalizeOpenVPNProto）。
func normalizeOVPNProto(p string) string {
	return warp.NormalizeOpenVPNProto(p)
}

// warpBridgeListen 是 WARP 前置 SOCKS5 的监听地址（内部用，不是给用户的）。
//
// 与 psiphonUnderlayListen 同一套思路：这个监听只服务「mihomo 拨出站」这一件事，
// 不该占用用户的「本地代理 / 局域网共享」配置项（那是 b.socksListen，要绑
// 0.0.0.0 的时候还得绑）。端口写 0 让内核选空闲端口，避免上一轮监听没收回时
// bind 失败 —— 真机上这个坑在 Psiphon 上游踩过（见 session.go 的说明）。
const warpBridgeListen = "127.0.0.1:0"

// connectNativeOpenVPNWARPMode 是 WARP 模式 + OpenVPN 的完整入口。
//
// 顺序（每一步都是下一步的前提，不能换）：
//
//	① 起 WARP 基础隧道（netstack 模式：不给它 tun，fd 留给 mihomo）
//	   并在 socksListen 上开本地 SOCKS5 → 这就是出口的前置
//	② 渲染「原生 openvpn 出站 + dialer-proxy: warp-bridge」的配置
//	③ 起 mihomo（tun 入站接系统 tun，出口指 bridge），预热验证、必要时换中继
//
// ① 必须在 ③ 之前：warp-bridge 是 mihomo 拨出口的必经之路，桥没起来
// 出口必然握手超时；而 ②③ 又必须在 ① 之后才知道 socksListen 能不能用。
// 前置「交接后数据面不通」的两个参数。
//
// 真机（0.2.155/0.2.156，2026-12-12 05:5x）证据链：前置与内核的握手是成功的
// （`Received handshake response`），但随后
//
//	[WG](warp-base) peer(...) - Sending keepalive packet
//	[WG](warp-base) peer(...) - Retrying handshake because we stopped hearing back after 15 seconds
//
// 也就是说 keepalive 发出去了、对端在 15 秒里一个字节都没回 —— 这条 UDP 会话
// （Cloudflare 任播，握手和后续包可能落到不同的边缘）实际是坏的。后果是：
//
//	OpenVPN 出口：中继 jp-221.112.188.5-1691 未能起来（出口在 32s 内没能开始转发: Timeout）
//	OpenVPN 出口：中继 jp-150.147.92.96-1479 未能起来（… Timeout）
//	OpenVPN 出口：中继 jp-183.76.241.248-1219 未能起来（… Timeout）
//
// 三个中继一起判死，40 秒之后前置自己重握手又通了（同一轮里 `handshake complete`
// 姗姗来迟）—— 也就是 32 秒窗口全花在等一条坏会话上。
//
// 所以交接之后**先用内核自己去敲一下前置**（/proxies/warp-base/delay 到字面 IP），
// 不通就换端点重来，而不是拿三个中继的 32 秒去试错。
const (
	frontHandoffTries = 2
	frontProbeTries   = 3
	// 0.2.249：合并窗 2.5s → 3s（与 waitWarpBaseReady 一起放宽）。真机 #4/#5/#6
	// 的健康握手在 2s 被取消、随后心跳里 839/1649/1340ms 才落定 → 窗口太短会把
	// 正在完成的握手掐断重发。
	frontProbeTimeoutMs = 3000

	// frontFirstProbeMinWindow 是「合并窗口还剩多少才值得发第 1 次交接探测」的门槛（0.2.247）。
	//
	// 真机 0.2.246 #2/#3：就绪等待 2s 失败后合并窗只剩 ~499ms，仍旧发了第 1 次探测
	// （ProbeProxyDelayContext 的 timeoutMs=2500 被裁成 ~399ms），注定 Timeout，
	// 白丢 400ms 才轮到主动心跳（161/173ms）放行。窗口不足 1200ms 时直接跳过这次
	// 探测进心跳 —— 心跳本来就是「前置此刻能不能过字节」的直接判据。
	frontFirstProbeMinWindow = 1200 * time.Millisecond

	// nativeWARPModeConnectBudget 是「WARP 前置 + OpenVPN 出口」这一整轮连接的总预算
	// （0.2.230 起，0.2.234 收紧）。
	//
	// 用户验收（0.2.234）：**失败轮 ≤15 秒报错**（候选握手另有 8s 总预算，超时
	// 立即失败换下一轮）。这条路径上的各段原来各管各的，叠起来能拖到几十秒；
	// 这里给一个总 deadline，到点就报「连接超时」。成功轮远用不到它（目标 ≤10s）。
	nativeWARPModeConnectBudget = 15 * time.Second
	// 超时后还需释放出站和 tun、写日志；不能等满 15s 才开始收尾。
	nativeCleanupReserve = 500 * time.Millisecond
	// 0.2.234 实测首个中继 5.4–5.8s。给它至少约 6s，再留完整的快判窗口。
	nativeExitReserve   = 6 * time.Second // 0.2.240：出口校验异步，不再预留 1s 快判窗
	nativeKernelReserve = 1750 * time.Millisecond
	// 0.2.239：9.8s → 14.3s：缓存命中也保留 15s 整轮预算（审计建议），
	// 只留 200ms 给成功回调和计时。原值 9.8s 把缓存命中的可用时间又砍掉了一截。
	nativeCachedBudget = 14300 * time.Millisecond

	// nativeWARPHandshakeTimeout 是 WARP 前置单端点握手预算（0.2.232）。
	//
	// 4s → 2.5s（用户要求）：真机日志里死端点各占 4s（「握手没完成（预算 4s）」），
	// 降到 2.5s 后失败端点少等 1.5s；健康端点实测 0.6–0.9s 就握手成功，仍有余量。
	// 与 warp.Options 的默认值（warp/session.go 的 2500ms）对齐。
	nativeWARPHandshakeTimeout = 2500 * time.Millisecond

	// 0.2.239：冷启动 / 缓存失效 / 重试的放宽预算（连接困难审计建议）。
	//
	// 15s 总预算扣掉出口握手/校验（nativeExitReserve）与内核（nativeKernelReserve）
	// 后，WARP 前置拨号只剩 ≈5.75s：2.5s 单端点握手只够试 2 个端点，第二次
	// 交接重试基本没时间。有缓存端点时保持 15s；没有可先试的缓存端点时放宽到
	// 26s，单端点握手 3.5s，给端点试错留出空间。
	nativeWARPModeColdBudget       = 26 * time.Second
	nativeWARPHandshakeTimeoutCold = 3500 * time.Millisecond
)

type nativeRoundStartKey struct{}

func nativeRoundContext(parent context.Context) (context.Context, context.CancelFunc) {
	// 0.2.239：没有更早的整轮 deadline 时按「冷启动」给宽预算；
	// Connect 入口会先按有没有缓存端点设好（见 nativeRoundContextFor）。
	return nativeRoundContextFor(parent, true)
}

// nativeRoundContextFor 设整轮起点与 deadline；已有起点（上层已设过）时只继承，
// 不再缩短/放宽 —— 避免内外两层预算打架。
func nativeRoundContextFor(parent context.Context, cold bool) (context.Context, context.CancelFunc) {
	if parent.Value(nativeRoundStartKey{}) == nil {
		parent = context.WithValue(parent, nativeRoundStartKey{}, time.Now())
		budget := nativeWARPModeConnectBudget
		if cold {
			budget = nativeWARPModeColdBudget
		}
		return context.WithTimeout(parent, budget-nativeCleanupReserve)
	}
	return context.WithCancel(parent)
}

// 缓存命中只认已握手并验通的端点；缓存失效转完整试检仍走普通预算。
func nativeKernelContext(ctx context.Context, cached bool) (context.Context, context.CancelFunc) {
	if start, ok := ctx.Value(nativeRoundStartKey{}).(time.Time); cached && ok {
		return context.WithDeadline(ctx, start.Add(nativeCachedBudget))
	}
	return context.WithCancel(ctx)
}

// errWarpBaseNoDataPlane 表示「前置交接给内核之后不转发字节」。
//
// 必须能被 errors.Is 认出来：调用方靠它决定「换端点重来」还是「这次连接直接失败」。
var errWarpBaseNoDataPlane = errors.New("前置交接后数据面不通")

// frontProbeVerdict 是「第 1 次交接探测就超时」之后的结论（0.2.163）。
type frontProbeVerdict int

const (
	// frontProbeKeepWaiting：内核没重握手、心跳还通 —— 可能只是内核出站还没接管。
	frontProbeKeepWaiting frontProbeVerdict = iota
	// frontProbeDeadFlaps：内核已自报重握手，会话真的断了。
	frontProbeDeadFlaps
	// frontProbeDeadHeartbeat：心跳也不通，整条链路在抖。
	frontProbeDeadHeartbeat
)

// frontHandoffTriesFor 决定本轮允许几次「换前置端点重来」（0.2.184）。
// 纯函数，便于用例钉住。
//
// 默认 2 次（frontHandoffTries）：交接后前置可能「握手成功但不转发」，换一个端点
// 往往就好了，而换端点不影响中继，用户没有感知。
//
// 但有一条例外：**本轮只有 1 个候选，且它刚失败过**。那时换前置端点重来，
// 只是拿一个新的前置去拨同一条已经判死的中继 —— 换了也还是它。
//
// 0.2.183 真机两次原文（同一节点 kr-125.141.9.212-50366，候选 1 个）：
//
//	[tunnel] 出口候选 1 个（首选 kr-125.141.9.212-50366 + 0 个备选中继）
//	[tunnel] OpenVPN 出口：中继 kr-125.141.9.212-50366 未能起来（出口在 12s 内没能开始转发: Timeout）
//	[tunnel] 中继全灭但前置一直在抖（最大心跳 739 ms ≥ 500 ms）：换端点重来而不是换节点
//	[tunnel] 出口候选 1 个（首选 kr-125.141.9.212-50366 + 0 个备选中继）   ← 又拨同一条
//	[tunnel] OpenVPN 出口：中继 kr-125.141.9.212-50366 未能起来（出口在 8s 内没能开始转发: Timeout）
//	[diag]   连接结束（成功=false） … 耗时=45.2s
//
// 45 秒换来的第二个结论和第一个一模一样。这种轮次应该 20 秒结束，把时间还给
// 用户点的那次里的下一个节点（`每次点击最多试 3 个`）。
func frontHandoffTriesFor(candidates int, onlyCandidateFailed bool) int {
	if candidates <= 1 && onlyCandidateFailed {
		return 1
	}
	return frontHandoffTries
}

// frontProbeVerdictOf 是那段判据的**纯函数形态**，专门为了能被用例钉住。
//
// 它决定的事很小但很贵：第 1 次探测超时之后，是再花 5 秒（剩下 2 次 × 2.5s）
// 还是立刻换端点。抽出来是因为 probeWarpBaseDataPlane 本身要吃一个真实
// apiPort，单测里跑不了，而这段判据恰恰是用户能感知到的那 5 秒。
//
// 两档判据都来自真机原文（0.2.162 第 3 轮）：
//
//	前置心跳 1：651 ms（内核自报重握手 1 次）   ← flaps 已经 >0
//	第 1/3 次 Timeout
//	[WG](warp-base) … Sending handshake initiation  ← 内核正在重握手
//
// 也就是说 flaps>0 这一档在真机上先命中；心跳那档兜的是「内核还没自报、
// 但链路已经整体不通」的情况。
func frontProbeVerdictOf(flaps int, state frontProbeState) frontProbeVerdict {
	if flaps > 0 {
		return frontProbeDeadFlaps
	}
	// **只有「问到了、前置没让字节过去」才算死**（0.2.177）。
	//
	// 0.2.176 真机：换端点后新内核起在 42059，心跳却还在敲旧端口 41667 →
	// `connect: connection refused` → 被这一档读成「整条链路在抖」→ 早判 →
	// 连接在第 1 次探测就放弃，白等 59.7 秒。控制器取不到时我们什么都没测到，
	// 不能拿它当证据，只能继续等剩下两次探测。
	if state == frontProbeDead {
		return frontProbeDeadHeartbeat
	}
	return frontProbeKeepWaiting
}

// probeWarpBaseDataPlane 用内核自己的 REST 接口验证「前置真的在转发字节」。
//
// 为什么不用本引擎的 socket 直接测：本进程在隧道内，直连测的是「这条链路」，而
// 不是「内核里那条 wireguard 出站」。只有让内核去拨，才能证明对流量的那条路是通的。
func probeWarpBaseDataPlane(ctx context.Context, apiPort int, fw *frontWatch, waitReady func(context.Context) int, report func(string)) error {
	// **先等内核里那条 wireguard 出站真的能过字节**（0.2.178）。
	//
	// 真机 0.2.177 的四次尝试，每一次的原文都是同一个形状：
	//
	//	[tunnel] WARP 前置移交内核 wireguard 出站（8.6.112.39:2408，MTU 1280…）
	//	[tunnel] [mihomo] [WG](warp-base) UDP bind has been updated / Interface state … now Up
	//	[tunnel] 前置交接后数据面未通（第 1/3 次）：Timeout
	//	[tunnel] [front] 前置心跳 1 失败：Timeout（连续 1 次，内核自报重握手 0 次）
	//	[tunnel] 前置 8.6.112.39:2408 本轮不成立（第 1/2 次）：换端点重来
	//
	// 内核刚 `Interface state … now Up`、握手响应还没回来（下一行才是
	// `Received handshake response`），我们就拿 2.5 秒去问它「能不能转发」——
	// 这是在测「内核起没起来」，不是在测「前置好不好」。判据再准也救不了问错的问题。
	//
	// `waitWarpBaseReady` 本来就是为这件事写的（0.2.150 起就用于出口预热），
	// 只是它一直排在交接探测**之后**。这一版把它提到前面：先等就绪，再判数据面。
	// 就绪探测本身就是 warp-base 的真实 HTTPS /delay，成功时复用同一证据。
	// 0.2.241（审计 P0）：前两段探测窗合并 —— 原「waitWarpBaseReady 2s」+「第 1 次
	// 交接探测 2.5s」是串行叠加的（真机第 2 次点击的 7.68s 就是它们加出来的）。
	// 现在两条共用一个 frontProbeTimeoutMs 的窗口：等待期里成功即放行，失败就用
	// 同一窗口剩下去做第 1 次探测，不再额外多等 2s。
	firstDeadline := time.Now().Add(time.Duration(frontProbeTimeoutMs) * time.Millisecond)
	readyMS := 0
	waited := time.Duration(0)
	attempts := 0
	hbMS := 0 // 0.2.244：第 1 次超时后那次主动心跳的实际耗时，并入下面的汇总行
	probeStart := time.Now()
	if waitReady != nil {
		wctx, wcancel := context.WithDeadline(ctx, firstDeadline)
		waitStart := time.Now()
		readyMS = waitReady(wctx)
		waited = time.Since(waitStart)
		wcancel()
	}
	// 0.2.243（审计 P1）：补打窗口内重试次数与总耗时 —— 「第 1/3 次 162ms 已通」
	// 但分项「前置探测」4369ms 这种情况，必须能从这行直接对上是哪一段烧掉的。
	defer func() {
		// 0.2.244（审计 P0-a）：主动心跳原来不计时，3075ms 里那段「等待 2001ms +
		// 探测 1 次」多出来的 1074ms 对不上账；现在把心跳耗时单独写出来。
		extra := ""
		if hbMS > 0 {
			extra = fmt.Sprintf("，前置心跳 %dms", hbMS)
		}
		report(fmt.Sprintf("前置交接探测：总用时 %dms（就绪等待 %dms，探测 %d 次，窗口 %dms%s）",
			time.Since(probeStart).Milliseconds(), waited.Milliseconds(), attempts, frontProbeTimeoutMs, extra))
	}()
	lastMsg := ""
	for i := 1; i <= frontProbeTries; i++ {
		var msg string
		var err error
		ms := 0
		doProbe := true
		switch {
		case i == 1 && readyMS > 0:
			ms = readyMS
			doProbe = false
		case i == 1:
			if time.Until(firstDeadline) < frontFirstProbeMinWindow {
				msg = fmt.Sprintf(
					"就绪等待后剩余窗口不足 %dms，跳过这次注定超时的探测",
					frontFirstProbeMinWindow/time.Millisecond)
				doProbe = false
			}
		}
		if doProbe {
			attempts++
			pctx := ctx
			var pcancel context.CancelFunc
			if i == 1 {
				pctx, pcancel = context.WithDeadline(ctx, firstDeadline)
			}
			msg, ms, err = subout.ProbeProxyDelayContext(pctx,
				apiPort, subout.WarpBaseName, subout.TraceURLByIP, frontProbeTimeoutMs)
			if pcancel != nil {
				pcancel()
			}
			// 0.2.243：第 1 次探测用的是「合并窗口的剩余时间」，客户端超时只说明
			// 这次没测出结论，不是控制器不可用 —— 按 Timeout 处理，后面还有
			// frontCtx 的整窗探测（原来会直接返回「控制器探测前置失败」把整轮判死）。
			if err != nil && pcancel != nil && ctx.Err() == nil &&
				errors.Is(err, context.DeadlineExceeded) {
				err = nil
				ms = 0
				if msg == "" {
					msg = "Timeout（合并窗口用尽）"
				}
			}
		}
		if cerr := ctx.Err(); cerr != nil {
			// 0.2.240（审计 P0）：探测窗口（frontDeadline）用尽也必须算「前置交接后
			// 数据面不通」，否则调用方既不摘端点也不换端点重试，只能整轮失败。
			return fmt.Errorf("%w：前置探测窗口用尽（%w）", errWarpBaseNoDataPlane, cerr)
		}
		if err != nil {
			// 接口本身用不了（控制器没起来 / 没有这条出站）：不是「前置坏」，
			// 但仍不能当作「数据面通了」继续往下走。
			return fmt.Errorf("%w：控制器探测前置失败: %v", errWarpBaseNoDataPlane, err)
		}
		if ms > 0 {
			// 单次探测成功不等于会话健康：内核累计重握手已到阈值 = 这条会话
			// 早断了（自愈要 ~30s），不能拿它当「数据面已通」往下预热 32 秒。
			// 必须在打「已通」之前拦，交回上层走换端点路径。
			if fw != nil && fw.rawFlapsNow() >= frontFlapsDead {
				return fmt.Errorf("%w：单次探测成功（%d ms）但内核累计重握手 %d 次（阈值 %d），会话已断，不宣称数据面已通",
					errWarpBaseNoDataPlane, ms, fw.rawFlapsNow(), frontFlapsDead)
			}
			report(fmt.Sprintf("前置交接后数据面已通：%d ms（第 %d/%d 次）", ms, i, frontProbeTries))
			return nil
		}
		lastMsg = msg
		report(fmt.Sprintf("前置交接后数据面未通（第 %d/%d 次）：%s", i, frontProbeTries, msg))

		// **第 1 次就超时：先问一句「是整条链路抖，还是内核出站这条腿断了」**（0.2.163）。
		//
		// 不改的话这里会把 3 次探测一次不落地烧完（2.5s × 3 = 7.5s），然后才换端点。
		// 真机 0.2.162 第 3 轮的原文顺序是：
		//
		//	[tunnel] [front] 前置心跳 1：651 ms（内核自报重握手 1 次）
		//	[tunnel] 前置交接后数据面未通（第 1/3 次）：Timeout
		//	[tunnel] [mihomo] [WG](warp-base) peer(…) - Sending handshake initiation
		//	[tunnel] 前置交接后数据面未通（第 2/3 次）：Timeout
		//	[tunnel] 前置交接后数据面未通（第 3/3 次）：Timeout
		//	[tunnel] 前置 8.6.112.238:2408 交接后不转发（第 1/2 次）：换端点重来
		//
		// 两个判据，都不需要猜：
		//
		//	① 内核已经自报重握手（flaps > 0）—— 会话确实断了。历史上这类会话
		//	   自愈要 ~30 秒，远超过探测窗口，等下去只是把 5 秒白送。
		//	② 主动心跳也挂 —— 整条链路都在抖，继续探测同样没有信息量。
		//
		// 反过来，若内核**没**重握手、心跳还通（自研能在同一条链路上过字节，
		// 只是内核出站还没接管），那它是可能自己好的：照旧等第 2、3 次。
		if i == 1 && fw != nil {
			// 0.2.227：早退判据看「已销账」的 flaps，不看 rawFlaps。
			// rawFlaps=1 但随后收到握手应答（已自愈）时，会话并没有断；以前这里
			// 一次探测超时就立刻判死，剩余 2 次探测（5s）被白白放弃。
			flaps := fw.flapsNow()
			state := frontProbeUnknown
			if flaps == 0 {
				var heard int
				state, heard = fw.probeNow(ctx, apiPort)
				hbMS = heard
				if cerr := ctx.Err(); cerr != nil {
					return fmt.Errorf("%w：前置心跳探测窗口用尽（%w）", errWarpBaseNoDataPlane, cerr)
				}
			}
			if state == frontProbeOK {
				// 0.2.241（审计 P0）：心跳探测成功就是「前置此刻能过字节」的确凿证据，
				// 直接放行，不再等剩下两次探测（原来会白烧 5s）。
				report("前置心跳探测成功（warp-base 可过数据）：直接放行，不再等剩余探测")
				return nil
			}
			switch frontProbeVerdictOf(flaps, state) {
			case frontProbeDeadFlaps:
				// 0.2.249：attempts==0 时压根没发过探测（就绪等待用满窗口、直接进心跳），
				// 不能再写成「第 1 次探测超时」——看日志的人会去找一次不存在的探测。
				if attempts == 0 {
					return fmt.Errorf(
						"%w：就绪等待超时且内核已自报前置重握手 %d 次（会话已断，不再等剩余 %d 次）：%s",
						errWarpBaseNoDataPlane, flaps, frontProbeTries-i, lastMsg)
				}
				return fmt.Errorf(
					"%w：第 1 次探测超时，内核已自报前置重握手 %d 次（会话已断，不再等剩余 %d 次）：%s",
					errWarpBaseNoDataPlane, flaps, frontProbeTries-i, lastMsg)
			case frontProbeDeadHeartbeat:
				if attempts == 0 {
					return fmt.Errorf(
						"%w：就绪等待超时且前置心跳也不通（整条链路在抖，不再等剩余 %d 次）：%s",
						errWarpBaseNoDataPlane, frontProbeTries-i, lastMsg)
				}
				return fmt.Errorf(
					"%w：第 1 次探测超时且前置心跳也不通（整条链路在抖，不再等剩余 %d 次）：%s",
					errWarpBaseNoDataPlane, frontProbeTries-i, lastMsg)
			}
			report("前置心跳仍通、内核未重握手：内核出站可能还在接管，继续等剩余探测")
		}
	}
	return fmt.Errorf("%w：%s", errWarpBaseNoDataPlane, lastMsg)
}

func (b *warpBackend) connectNativeOpenVPNWARPMode(
	ctx context.Context, req Request, report func(string),
	tunFD int, userSocksListen string,
) (res Result, err error) {
	b.clearNativeExitNodeIDs()
	defer func() {
		if err != nil {
			b.clearNativeExitNodeIDs()
		}
	}()
	// protect 纯观测基线：本轮（一次 connectNativeOpenVPNWARPMode 调用）开始时的
	// 进程级累计值。日志与失败提示都按「本轮增量」说话，累计数只作为括注，
	// 不再把累计 95 次误读成每轮新增 95 次。
	protectBase := warp.ProtectStatsSnapshot()
	defer func() {
		if err != nil {
			err = withProtectFailureHint(err, protectBase, warp.ProtectStatsSnapshot())
		}
	}()
	// 0.2.239：冷启动（没有可先试的缓存端点）时整轮预算 26s、单端点握手 3.5s。
	// 0.2.240：整轮一律按 26s 给（缓存命中首轮仍由 nativeCachedBudget 与
	// frontDeadline 掐在 15s 内）；缓存端点失效后的重试轮才能有余量切到 26s。
	cold0 := b.preferEndpoint(req.Proto) == ""
	// 即便单独调用也有上限；Connect 已经设过时只继承更早的 deadline。
	ctx, cancel := nativeRoundContextFor(ctx, true)
	defer cancel()
	deadline, _ := ctx.Deadline()
	// 前置桥用自己的回环端口，不占用户的本地代理配置；用户的那个（可能绑
	// 0.0.0.0）在 WARP 基隧道里另开，见下面 Dial 的传参。
	bridgeListen := warpBridgeListen
	// 新一轮连接：先解除上一轮留下的替换保护期（见 subout.NewAttempt）。
	// 必须在这里，而不是在 Start 里 —— 保护期要挡的正是「不是从连接入口进来的」
	// 那些整份替换。
	subout.NewAttempt()
	// 前置旁证：内核自报的重握手 + 主动心跳（见 front_watch.go）。
	// 只读，不参与决策；失败轮结束后会打一行小结。
	fw := newFrontWatch(report)
	// 中继死因（0.2.160）：内核自报某条出口 ping-restart 超时 = 它已经不转发，
	// 立刻记进失败记忆，下一轮排序不再选它（见 openvpn_watch.go）。
	ow := newOpenVPNWatch(report, b.markOpenVPNFailed)
	// 让观察器知道「出口组现在指哪条」：备选闲着超时不算节点的账（0.2.217）。
	ow.setActiveFn(b.activeExit)
	if userSocksListen != "" && userSocksListen != bridgeListen {
		report(fmt.Sprintf("本地代理监听 %s 在 WARP 前置就绪后另开（前置桥用 %s）",
			userSocksListen, bridgeListen))
	}
	// 出口的 MTU 必须按「用户选定的前置协议」的实际隧道 MTU 算，不能用常量：
	// wwarp 的内层是 1280-80=1200，其它协议是 1280。写死 1220 时，1280 前置下
	// 每个满包 1289 字节必分片，1200 前置下更是直接越界。
	frontMTU := warp.FrontMTUFor(req.Proto, req.MTU)
	_, cands, err := b.connectNativeWARPOpenVPN(ctx, tunFD, "", bridgeListen, frontMTU, report)
	if err != nil {
		return Result{}, err
	}
	spec := cands.Spec
	// 候选渲染完成：现在才知道 openvpn-exit~1/2 分别是哪个节点。
	ow.bind(cands)
	// 中继候选在重试之间不变：换来换去只换**前置端点**。
	//
	// 见 errWarpBaseNoDataPlane / frontHandoffTries：交接之后前置可能「握手成功但
	// 不转发」，实测要 30 秒才自愈，而出口预热窗口只有 32 秒。与其等它自愈，
	// 不如换一个端点重来 —— 换端点不影响中继，用户没有感知。
	var (
		baseEndpoint string
		warpBase     *subout.WARPBase
		bridgeAddr   string
		activeSess   *warp.Session
		apiPort      int
		mixedPort    int
	)
	// 前置重握手超标 → 把这条端点从「已验证」里摘掉（0.2.167）。
	//
	// 真机 0.2.166：8.6.112.117 连续三轮被缓存排到最前，每轮的上游实测都在掉
	// （2081 → 1511 → 571 KB/s），第三轮才因「交接后不转发」被摘；而同一轮里
	// `内核自报前置重握手` 数到 22 次、连续 `Handshake did not complete after
	// 5 seconds (try 2…19)`。那点残余流量让心跳还能通 170ms，于是它既不算死、
	// 也不被遗忘 —— 下次又排最前。
	//
	// 必须在 baseEndpoint 声明之后装：闭包要捕获它，每轮循环会重新赋值。
	fw.setFloodHook(func(rawFlaps int) {
		ep := baseEndpoint
		if ep == "" {
			return
		}
		report(fmt.Sprintf(
			"[front] 前置重握手 %d 次（阈值 %d，会话累计）：这条会话已失效，摘掉端点 %s，下次不再优先选它",
			rawFlaps, frontFlapFlood, ep))
		b.forgetVerifiedEndpoint(req.Proto, ep)
		b.forgetEndpointIf(req.Proto, ep)
		// 如果这条会话**已经连上**，那它现在是一条「用户以为能用、其实不能用」
		// 的链路 —— 通知上层重连（0.2.185）。
		b.notifyFrontDead(ep, rawFlaps)
	})
	// 单候选且已判死 → 不做第二次「换前置端点重来」（0.2.184，见 frontHandoffTriesFor）。
	handoffTries := frontHandoffTries
	if len(cands.NodeIDs) == 1 {
		handoffTries = frontHandoffTriesFor(1, b.openVPNRecentlyFailed(cands.NodeIDs[0]))
	}
	if handoffTries < frontHandoffTries {
		report("本轮只有 1 个候选且它刚失败过：不再换前置端点重来（换了也是同一条中继），直接换节点")
	}
	for try := 1; try <= handoffTries; try++ {
		// 0.2.240（审计 P0）：缓存端点首轮沿用缓存预算（14.3s / 2.5s），
		// 缓存端点被摘掉后的重试轮切冷启动预算（26s / 3.5s）。
		cold := cold0 || try > 1
		handshakeTimeout := nativeWARPHandshakeTimeout
		if cold {
			handshakeTimeout = nativeWARPHandshakeTimeoutCold
		}
		attemptDeadline, _ := ctx.Deadline()
		if !cold && b.preferEndpoint(req.Proto) != "" {
			if start, ok := ctx.Value(nativeRoundStartKey{}).(time.Time); ok {
				if cd := start.Add(nativeCachedBudget); cd.Before(attemptDeadline) {
					attemptDeadline = cd
				}
			}
		}
		frontDeadline := attemptDeadline.Add(-nativeExitReserve)
		dialDeadline := frontDeadline.Add(-nativeKernelReserve)
		dialCtx, stopDial := context.WithDeadline(ctx, dialDeadline)
		if err := dialCtx.Err(); err != nil {
			stopDial()
			return Result{}, fmt.Errorf("前置拨号窗口已用尽（保留出口握手和校验时间）: %w", err)
		}
		// WARP 基础隧道：fd 交给我们（mihomo），所以基础协议走进程内 netstack。
		// 这一步本身就会在 socksListen 起 SOCKS5（session.go:283 注释：fd 模式
		// 也要开，它是「本地代理 / 局域网共享」的唯一入口 —— 这里正好被我们复用
		// 成出口的前置）。
		//
		// 必须在 warp.Apply 之后：Apply 会重设 fd / MTU 等全局状态。
		// 前置交接：WARP 拨号（含试检/缓存命中）→ 交给内核（wireguard 出站或
		// warp-bridge）→ 交接数据面探测。内核接管 tun 的那段时间记在「tun 建立」，
		// 这里在调用内核前停表，保证两段不重叠（0.2.233）。
		finishFront := connectTimingFrom(ctx).span(connectStageDial)
		prefer := b.preferEndpoint(req.Proto)
		// 0.2.240（审计 P0）：首轮有可交给内核 wireguard 出站的缓存端点时，
		// 跳过 warp.Dial 的 netstack 握手/出口验证，直接走内核单次握手探测；
		// 失败（errWarpBaseNoDataPlane）会在下一轮换端点走完整试检。
		skipPreferVerify := false
		if !cold && prefer != "" {
			if _, ok := warp.BuildWARPBaseParams(req.Proto, prefer, frontMTU); ok {
				skipPreferVerify = true
			}
		}
		baseSess, berr := warp.Dial(dialCtx, warp.Options{
			Proto:      req.Proto,
			Endpoint:   req.Endpoint,
			Prefer:     prefer,
			PreferList: b.loadVerified(req.Proto, 24),
			KnownBps:   b.loadVerifiedBps(req.Proto, 24),
			OnVerified: func(endpoint string, bps int64) {
				b.rememberVerified(req.Proto, endpoint, bps)
			},
			IPv6:   req.IPv6,
			Sample: 2,
			// 0.2.232：握手超时 4s → 2.5s（用户要求）。0.2.239：冷启动 3.5s。
			// 缓存命中那条也按同一预算判（预算由 endpointHandshakeBudget 取）。
			HandshakeTimeout: handshakeTimeout,
			VerifyTimeout:    8 * time.Second,
			// 0.2.239：连接期跳过测速门槛（审计建议）。FastHandoff 下 800 KB/s 的
			// 4 流测速会挤占拨号时间（已通过出口验证的端点还要再量 6s+），
			// 把预算留给握手与交接；速度留给连接后的后台测速/自动换点。
			MinSpeedBps: 0,
			SpeedTries:  nativeFrontSpeedTries,
			FastHandoff: true,
			// 0.2.240：缓存端点跳过 netstack 预验（见 warp.Options.SkipPreferVerify）。
			SkipPreferVerify: skipPreferVerify,
			Budget:           time.Until(dialDeadline),
			SocksListen:      bridgeListen,
			SocksRequired:    true,
			SocksInternal:    true,
			Rules:            b.rules,
			Report:           func(s string) { report("[warp] " + s) },
		})
		stopDial()
		if berr != nil {
			finishFront()
			return Result{}, fmt.Errorf("WARP 前置隧道建立失败: %w", berr)
		}
		baseEndpoint = baseSess.Endpoint
		// 0.2.243（审计 P0）：**探测通过之前不写 24h 缓存**。跳过 netstack 预验的
		// 快路径下 warp.Dial 一次握手都没做，这里就 rememberEndpoint 等于把
		// 「还没验过的端点」记成上次成功用过 —— 失败后又留在缓存里拖下一轮。
		// 改到内核交接 + 数据面探测都通过后再写（见下面 kerr == nil 分支）。
		// 换端点 = 换会话：重握手计数不许从上一条继承（0.2.180）。
		fw.noteEndpoint(baseEndpoint)

		subout.SetLogf(func(s string) {
			b.noteMihomoTCPMatch(s)
			b.noteLocalFailureLine(s)
			fw.observe(s)
			ow.observe(s)
			report(s)
		})

		// wg / awg 前置优先移交给 mihomo 内核原生 wireguard 出站（WARPBase）：
		// 1. 预先关闭 netstack 的 baseSess，确保 Cloudflare 同一把私钥绝不同时存在两条会话互踢；
		// 2. 通过 subout.SetSocketHook 接入 VpnService.protect，保证 mihomo UDP 出站不被系统 tun 抓走。
		// 不支持的类型（masque / masque-h2 / wwarp）回落到本地 warp-bridge SOCKS5 桥。
		warpBase, bridgeAddr = nil, ""
		if wb, ok := warp.BuildWARPBaseParams(req.Proto, baseEndpoint, frontMTU); ok {
			warpBase = &subout.WARPBase{
				PrivateKey:    wb.PrivateKey,
				PeerPublicKey: wb.PeerPublicKey,
				Address4:      wb.Address4,
				Address6:      wb.Address6,
				Endpoint:      wb.Endpoint,
				MTU:           wb.MTU,
				Jc:            wb.Jc,
				Jmin:          wb.Jmin,
				Jmax:          wb.Jmax,
				I1:            wb.I1,
			}
			report(fmt.Sprintf("WARP 前置移交内核 wireguard 出站（%s，MTU %d，消除本地 SOCKS 跳）",
				baseEndpoint, wb.MTU))
			baseSess.Close()
			activeSess = warp.NewHandoffSession(req.Proto, baseEndpoint)
		} else {
			bridgeAddr = baseSess.InternalSocksAddr()
			if bridgeAddr == "" {
				baseSess.Close()
				finishFront()
				return Result{}, fmt.Errorf("WARP 前置的本地 SOCKS 没有拿到实际端口（内部错误）")
			}
			report(fmt.Sprintf("WARP 前置桥就绪：%s", bridgeAddr))
			activeSess = baseSess
		}
		finishFront()

		// 系统 tun 使用 mihomo 固定的 198.18.0.1/30，同步告知 HostStackProbeInTunnel，
		// 否则它会按 172.16.0.2 比对误判「本进程不在隧道内」。
		warp.SetOpenVPNLocalAddr("198.18.0.1")
		cached := !cold && prefer != "" && baseEndpoint == prefer
		kernelCtx, stopKernelAttempt := nativeKernelContext(ctx, cached)
		frontCtx, stopFront := context.WithDeadline(kernelCtx, frontDeadline)
		kapi, kmixed, kerr := b.startNativeWARPOpenVPNKernel(
			kernelCtx, frontCtx, spec, cands, tunFD, "", bridgeAddr, warpBase, 1280, fw, ow, protectBase, report)
		stopFront()
		if cached && errors.Is(kerr, context.DeadlineExceeded) && kernelCtx.Err() == context.DeadlineExceeded {
			kerr = fmt.Errorf("缓存命中连接预算 %s 用尽: %w", nativeCachedBudget, kerr)
		}
		stopKernelAttempt()
		fw.logSummary()
		if kerr == nil {
			apiPort, mixedPort = kapi, kmixed
			// 0.2.243：前置探测通过后才把端点写进 24h 缓存（成功轮本身也是证据）。
			b.rememberEndpoint(req.Proto, baseEndpoint)
			report(fmt.Sprintf("前置端点探测通过，存入 24h 缓存：%s", baseEndpoint))
			b.setNativeExitNodeIDs(cands.NodeIDs)
			// 出口死了就切走（0.2.165）。内核起来之后才有 apiPort，所以装在
			// 这里而不是创建 ow 的地方；切换只做一次，见 openvpnWatch.switched。
			ow.setSwitch(kapi, func(deadName string) {
				next := pickNextEgress(cands, ow.deadSet(), deadName)
				if next == "" {
					report(fmt.Sprintf(
						"[出口] %s 已停止收包，且没有还活着的备选出入口可切（本轮先保持）", deadName))
					return
				}
				if err := b.switchNativeEgressExit(context.Background(), kapi, next); err != nil {
					report(fmt.Sprintf("[出口] %s 已停止收包，切到 %s 失败（%v）", deadName, next, err))
					return
				}
				report(fmt.Sprintf("[出口] %s 已停止收包，出口组已切到 %s（新连接走它）",
					deadName, next))
			})
			break
		}
		warp.SetOpenVPNLocalAddr("")
		// 0.2.227：先停止采集本地失效证据，再主动 Stop 内核 —— 否则旧出站关闭时
		// 的 use of closed network connection 会被当成「本地会话失效」，把一次
		// 正常的中继全灭误判成“旧会话失效，正在重建”。
		b.endLocalFailureWindow()
		subout.StopBefore(deadline.Add(nativeCleanupReserve - 200*time.Millisecond))
		activeSess.Close()
		// **退场内核的日志不能再算到下一轮头上**（0.2.202）。
		//
		// `subout.Stop()` 只调 `executor.Shutdown()`，它返回时旧内核的 goroutine
		// 还在跑（同一份日志里第 368 行已经打了 `Mihomo shutting down`，
		// 400–443 行仍持续输出该实例的 `[WG](warp-base) Sending keepalive`，
		// 一直打到下一轮启动）。而日志回调是 `logf.Load()` 现取的，所以下一轮
		// 装上新的 fw/ow 之后，**旧内核的行会喂进新会话的前置看门狗**。
		//
		// 真机 0.2.201 第 3 轮原文（时间顺序）：
		//
		//	[tunnel] [mihomo] Mihomo shutting down
		//	[tunnel] 前置 8.6.112.102:2408 本轮不成立（第 1/2 次）：换端点重来
		//	[tunnel] [warp] 8.6.112.199:2408 握手成功，验证出口…
		//	[tunnel] [front] 内核自报前置重握手（第 3 次）：… Handshake did not
		//	         complete after 5 seconds, retrying (try 2)
		//
		// 那个「第 3 次」来自已经关掉的内核 —— 新端点当时一次都没握过手。
		// 前两次是旧端点（8.6.112.102）的账，第三次是旧内核的残响，混在一起
		// 只会把「新前置到底稳不稳」的判断搞乱（这一轮随后就被
		// `换了前置端点…重握手计数清零` 冲掉了，但换个时序就可能触发 flood 判据）。
		//
		// 这里把它降级成「只打日志、不喂看门狗」，下一轮开头会重新装上观察者。
		// 注意这行必须留在失败分支里：成功路径是上面那个 `break`，不会走到这。
		subout.SetLogf(func(s string) { report(s) })
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		// **中继全灭但前置在抖 ⇒ 当成「换端点」重来，不要换节点**（0.2.169）。
		//
		// 真机 0.2.168 的对照太清楚了，同一个中继 `jp-39.111.147.54-1195`：
		//
		//	失败轮  [front] 前置心跳 1：893 ms
		//	        中继 … 未能起来（出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）
		//	成功轮  [front] 前置心跳 1：170 ms
		//	        中继 … 预热通过（第 2 个候选先到）
		//
		// 那三个「同时全灭」不是节点的结论，是**前置抖动时 20s 窗口根本不够中继
		// 完成握手**。而旧逻辑会把它当成「这个节点不行」，让 Kotlin 换下一个节点 ——
		// 可换节点要重新建前置，代价远大于换一个前置端点，而且下个节点还要再赌一次。
		//
		// 判据两条（任一成立）：
		//   ① 最近连续慢/失败 ≥2 次（frontLaggyVerdict，单次尖峰不算）；
		//   ② 内核累计重握手 ≥ frontFlapsDead —— 会话已断，心跳偶尔还能通也不代表前置好。
		// 前置健康时中继全灭仍然是节点的结论，照旧返回让上层换节点。
		laggyNow, rawFlaps := fw.laggy(), fw.rawFlapsNow()
		// 0.2.226：单次高延迟（≥1000ms）且本轮所有中继都没有 handshake complete
		// 也必须归因前置抖动，而不是把中继全灭直接判成节点的结论。
		//
		// 真机：一次心跳 1266ms、三条中继 11s/20s 全超时，slowStreak 只有 1，
		// 旧判据放行 → 节点被记失败、App 消耗一次名额。独立判据不改变
		// frontLaggyVerdict(slowStreak≥2) 与 rawFlaps 门限。
		spikeRaw := fw.spike()
		haveRelayHandshake := ow != nil && ow.anyHandshakeComplete()
		spikeNow := spikeRaw && !haveRelayHandshake
		if !errors.Is(kerr, errWarpBaseNoDataPlane) &&
			frontJitterVerdict(laggyNow, rawFlaps, spikeRaw, haveRelayHandshake) {
			why := fmt.Sprintf("连续慢/失败 %d 次（最大心跳 %d ms）", fw.slowStreakNow(), fw.maxLatencyMs())
			if rawFlaps >= frontFlapsDead {
				why = fmt.Sprintf("内核累计重握手 %d 次（阈值 %d）", rawFlaps, frontFlapsDead)
			} else if spikeNow && !laggyNow {
				why = fmt.Sprintf("单次心跳 %d ms ≥ %d ms 且本轮中继均无握手完成",
					fw.maxLatencyMs(), frontSpikeMs)
			}
			report(fmt.Sprintf(
				"中继全灭但前置不可信（%s）：这轮不是节点的结论，换端点重来而不是换节点", why))
			// **说了「不是节点的结论」，记账就必须一起收回**（0.2.213）。
			//
			// 真机 0.2.212 US 轮：这一支判完「换端点重来」之后，两个中继还留在
			// 失败记忆里 → 换端点后的第二轮只拿到 11s 短窗，两秒之内又全灭，
			// 整轮 87.8s 收场。判据和记账各说一套，用户买到的是双倍的等待。
			//
			// 只撤**本轮**的（beginWarmupRound/noteWarmupMarked 负责圈定范围）：
			// 上一轮前置健康时的满窗失败是有效证据，不许一起抹掉。
			if ids := b.undoWarmupRoundMarks(); len(ids) > 0 {
				report(fmt.Sprintf(
					"前置抖动轮：撤销本轮 %d 个中继的失败记忆（%s）—— 它们下次照旧拿满窗",
					len(ids), strings.Join(ids, "、")))
			}
			kerr = fmt.Errorf("%w：前置抖动导致中继预热窗不够（%v）", errWarpBaseNoDataPlane, kerr)
		}
		// 只有「前置不转发 / 前置抖动导致假死」这两种才值得换端点重来；其它失败
		// （tun fd 失效、配置渲染失败）换端点也没用，直接返回。
		//
		// 0.2.226：本地会话失效（旧 socket 已关闭 / 网络不可达 / 孤立 EPERM）
		// 既不该摘端点，也不该继续换端点重试 —— 交给 Engine 复位后重建。
		if errors.Is(kerr, errWarpBaseNoDataPlane) {
			if b.localSessionFailureSeen(kerr.Error()) {
				return Result{}, fmt.Errorf("%w（本地会话失效：不摘端点，等待重建）", kerr)
			}
			// 0.2.243（审计 P0）：探测没过就**无条件**把端点从缓存里剔除 ——
			// 以前只在 try < handoffTries 时摘，最后一次重试失败会把坏端点留在
			// 24h 缓存里，下一次连接又先试它。用户取消（ctx 已结束）不算端点坏。
			if ctx.Err() == nil {
				b.forgetVerifiedEndpoint(req.Proto, baseEndpoint)
				b.forgetEndpointIf(req.Proto, baseEndpoint)
			}
		}
		if errors.Is(kerr, errWarpBaseNoDataPlane) && try < handoffTries {
			report(fmt.Sprintf("前置 %s 本轮不成立（第 %d/%d 次）：换端点重来",
				baseEndpoint, try, handoffTries))
			continue
		}
		return Result{}, kerr
	}
	if userSocksListen != "" {
		if !activeSess.ListenUserSocks(ctx, userSocksListen, report) {
			report(fmt.Sprintf("本地代理监听 %s 起不来（不影响出口本身）", userSocksListen))
		}
	}
	_ = apiPort
	_ = mixedPort

	b.mu.Lock()
	b.session = activeSess
	b.subEgressKind = "openvpn"
	b.mu.Unlock()

	exitIP, exitCountry := b.SubEgressInfo()
	if exitCountry == "" {
		exitCountry = b.openvpnCountryLocked()
	}
	return Result{
		ExitIP:   exitIP,
		Country:  exitCountry,
		Endpoint: baseEndpoint,
		Egress:   "openvpn",
	}, nil
}

// openvpnCountryLocked 读节点列表里自报的国家（实测解析不到时兜底）。
func (b *warpBackend) openvpnCountryLocked() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openvpnCountry
}

// connectNativeWARPOpenVPN 用原生出站建 WARP + OpenVPN 出口。
//
// 数据面：系统 tun（Kotlin 已建）→ mihomo tun 入站 → openvpn 出站
//
//	→ warp-bridge SOCKS → 本引擎 WARP netstack → VPN Gate 服务器
//
// 与老路径相比，改变的是「流量谁在搬」：
//
//	老：系统 tun ← 自研包泵 ← ovpn.Client ← SOCKS ← WARP
//	新：系统 tun ← mihomo(tun 入站 + openvpn 出站) ← SOCKS ← WARP
func (b *warpBackend) connectNativeWARPOpenVPN(
	ctx context.Context, tunFD int, iface, bridgeAddr string, frontMTU int,
	report func(string),
) (*nativeWARPOpenVPNReady, *nativeEgressCandidates, error) {
	if tunFD <= 0 {
		// WARP 模式下 Kotlin 侧已经建了 tun（openvpnTunProvider 那一路），
		// 拿不到 fd 就没有 tun 入站，原生出站收不到任何流量。
		return nil, nil, fmt.Errorf("WARP + OpenVPN 原生出口需要系统 tun fd，但这次没有拿到")
	}
	b.mu.Lock()
	ids := append([]string(nil), b.openvpnIDs...)
	b.mu.Unlock()
	ids = b.freshOpenVPNIDs(ids, report)
	cands, err := b.buildWARPOpenVPNEgress(ids, bridgeAddr, frontMTU, report)
	if err != nil {
		return nil, nil, err
	}
	report(fmt.Sprintf("WARP 模式：OpenVPN 出口候选 %d 个（首选 %s + %d 个备选中继）",
		len(cands.NodeIDs), cands.NodeIDs[0], len(cands.NodeIDs)-1))
	return &nativeWARPOpenVPNReady{NodeID: cands.NodeIDs[0]}, cands, nil
}

// nativeObjectRules 汇总要交给原生内核的分流规则（0.2.246）。
//
// 口径与订阅模式的启动分支一致：bypass-cn 才需要 CN 名单（cn-cidrs.txt +
// 内置域名表），其它策略只传用户自定义规则。以前这里一个都不传，分流只能由
// 系统 VPN 侧用数千次 excludeRoute 表达 —— 0.2.245 三截日志量到：
//
//	#1（无 cn-cidrs.txt）：路由 2ms、建接口 34ms
//	#2–#6（文件已落盘）：路由 89–180ms、建接口 413–922ms（0.2.244 一度 3.1s）
//
// 现在内核自己执行规则，系统 VPN 那条路只需写 0.0.0.0/0。
func (b *warpBackend) nativeObjectRules() (rulePolicy, ruleText string, cnCIDRs, cnDomains []string) {
	b.mu.Lock()
	policy := b.rulePolicy
	text := b.ruleText
	b.mu.Unlock()
	if strings.EqualFold(strings.TrimSpace(policy), string(warp.PolicyBypassCN)) {
		cnCIDRs, _ = b.loadCNRoutes()
		cnDomains = warp.BuiltinCNDomains()
	}
	return policy, text, cnCIDRs, cnDomains
}

// startNativeWARPOpenVPNKernel 启动承载原生出口的内核并完成预热验证。
//
// 与订阅模式的区别：这里要额外渲染一个 socks5 类型的 warp-bridge 出站，
// 让所有节点（含出口）都经 WARP netstack 出去 —— 这正是 WARP 模式的定义。
func (b *warpBackend) startNativeWARPOpenVPNKernel(
	ctx, frontCtx context.Context, spec *subout.EgressSpec, cands *nativeEgressCandidates,
	tunFD int, iface, bridgeAddr string, warpBase *subout.WARPBase,
	mtu int, fw *frontWatch, ow *openvpnWatch, protectBase warp.ProtectSnapshot,
	report func(string),
) (apiPort, mixedPort int, err error) {
	// 内核接管系统 tun（dup fd → 建内核 tun 入站 → REST API 就绪）的时间记
	// 「tun 建立」。出口候选预热与校验在 addTun 之后，不混进这一段。
	tunStarted := time.Now()
	tunRecorded := false
	addTunTiming := func() {
		if tunRecorded {
			return
		}
		tunRecorded = true
		connectTimingFrom(ctx).add(connectStageTun, time.Since(tunStarted))
	}
	defer addTunTiming()
	apiPort = freeLoopbackPort()
	mixedPort = freeLoopbackPort()
	dnsPort := freeLoopbackPort()
	if apiPort == 0 || mixedPort == 0 || dnsPort == 0 {
		return 0, 0, fmt.Errorf("分配本地端口失败")
	}
	// **tun fd 必须先 dup 再交给内核**（0.2.98 真机 SIGABRT 根因）。
	//
	// tombstone 原文：
	//
	//	SIGABRT  fdsan: failed to exchange ownership of file descriptor:
	//	fd 171 is owned by ParcelFileDescriptor 0x86742cc, was expected to be unowned
	//
	// 171 正是 Kotlin 这次 establish 出来的 tun。sing-tun 在 Stop()/Shutdown()
	// 时直接 close 这个 fd，而它的 fdsan owner tag 仍属于 Kotlin 的
	// ParcelFileDescriptor —— Kotlin 随后关同一个号就是「双主」，native abort，
	// Java 层 catch 不到，用户看到的就是点连接后闪退。
	//
	// 订阅模式那条路（warpbackend.go 的 dupTunFD）早就是这么做的，本文件是
	// 0.2.96 新写的分支，漏了这一步。dup 出来的新号没有 owner tag，内核关它
	// 不会留脏标记，号被复用也不会再撞 fdsan。
	kernelTunFD := tunFD
	dupOwned := false
	// 连接已经被取消（用户点断开 / 看门狗重连 / 系统撤销）时不要往下走：
	// 这一刻 Kotlin 可能已经把 PFD 关了，我们手里的号随时会失效。
	if cerr := frontCtx.Err(); cerr != nil {
		return 0, 0, cerr
	}
	// 避开上一轮内核刚用过的号（0.2.201，见 tunfd_unix.go 的证据表）。
	prevKernelTunFD := b.lastKernelTunFD
	if d, derr := dupTunFDAvoiding(tunFD, prevKernelTunFD); derr == nil {
		kernelTunFD, dupOwned = d, true
		b.lastKernelTunFD = d
		report(fmt.Sprintf(
			"内核用 tun fd %d（dup 自 %d，避开上一轮 %d，避免 fdsan 双主导致闪退）",
			d, tunFD, prevKernelTunFD))
	} else {
		// **dup 失败必须整次失败**（0.2.98 真机闪退根因）。
		//
		// 0.2.98 这里只打了一句警告就继续用原始 fd。真机现场：
		//
		//	[app] 正常退出（服务停止）            ← 用户点了断开，Kotlin 关掉 tun
		//	[tunnel] 注意：dup tun fd 失败（bad file descriptor），仍直接用原 fd
		//	[mihomo] [TUN] Tun adapter listening at: xehn-sub(fd=198)…
		//	SIGABRT fdsan: fd 198 is owned by unique_fd 0x7be92bba3c,
		//	        was expected to be unowned
		//
		// 那个号在 Kotlin 关掉 PFD 之后已经被系统回收、分配给了别的对象；
		// mihomo 启动后又把它当自己的 tun 关了一次 → fdsan abort。
		// dup 拿到 EBADF 就是「这个 fd 已经不归我们了」的直接证据，此时
		// 唯一安全的动作是放弃这次连接。
		return 0, 0, fmt.Errorf(
			"系统 tun 已失效（%v）：连接多半已被取消，请重新连接", derr)
	}
	// 内核没接管之前，副本归我们关；一旦 Start 成功，它归 sing-tun，
	// 再关一次就会误伤被复用的号。
	closeDup := func() {
		if dupOwned {
			closeTunFD(kernelTunFD)
			dupOwned = false
		}
	}
	// tun MTU 必须与**出口能承载的尺寸**一致（0.2.133）。
	//
	// 以前这里直接写系统 tun 的 MTU（1280）。内核按 1280 给 TCP 切段（MSS≈1240），
	// 而这条「WARP 前置 → OpenVPN 家宽节点」只能装下 nativeOpenVPNMTUFor(1280)=1192
	// 的载荷；超出的段在双跳封装里被静默丢弃（PMTUD 被隧道挡住，不回 ICMP）。
	// 症状是「小请求正常、大包全丢」：Google Play 的 TLS 握手/证书链、HTTP/2
	// 大帧全部卡死，而普通网页看起来还行（用户 2026-12-11 报障）。
	tunMTU := nativeOpenVPNMTUFor(mtu)
	if tunMTU <= 0 {
		tunMTU = mtu
	}
	// 0.2.246（真机实测）：把分流策略交给内核，和订阅模式同一套口径
	// （见 warpbackend.go 的订阅启动分支）。
	//
	// 为什么不传不行：0.2.245 新拆出的三截日志直接量到了代价 ——
	//	#1（还没有 cn-cidrs.txt）路由 2ms、建接口 34ms
	//	#2–#6（cn-cidrs.txt 已落盘）路由 89–180ms、建接口 413–922ms
	// 数千条 excludeRoute 让系统 netd 提交路由表慢 12–27 倍；0.2.244 一度到 3.1s。
	// 内核拿不到 RulePolicy/CNCIDRs 时，bypass-cn 只能由系统 VPN 侧用
	// excludeRoute 表达 —— 那是 VpnService.Builder 唯一能表达「挖掉这些网段」的方式，
	// 代价随网段数线性上涨（且 0.2.246 起 applyRoutePolicy 对 forMihomo 早返回，
	// 系统 VPN 只写 0.0.0.0/0，分流全在这里做，还能升级成域名级）。
	rulePolicy, ruleText, cnCIDRs, cnDomains := b.nativeObjectRules()
	yamlText, berr := subout.BuildConfig(subout.Options{
		TUNFD: kernelTunFD,
		MTU:   tunMTU,
		// 桥模式：节点（含出口的拨号）全部 dialer-proxy 到 warp-bridge。
		BridgeAddr: bridgeAddr,
		// 本引擎的 SOCKS5 已经实现 UDP ASSOCIATE（见 warp/socks_udp.go），
		// 所以 udp 传输的 OpenVPN 节点也能经这条桥拨出。不声明的话 mihomo
		// 会拒绝 udp 出站，等于只剩极少数 tcp 节点可用。
		BridgeUDP: true,
		// **WARP 前置优先渲染成内核自己的 wireguard 出站**（0.2.104）。
		//
		// 这是电脑版的结构：openvpn 出站的 dialer-proxy 直接指向 wireguard 出站，
		// 中间没有本地 SOCKS 跳。真机实测同一节点两条路径差 68 倍
		// （本引擎客户端 22.5 MB/s vs 经桥的出口 329 KB/s），差别就在这一跳。
		// warpBase 为空时 BuildConfig 会回落到 warp-bridge，行为与以前一致。
		WARPBase:  warpBase,
		MixedPort: mixedPort,
		DNSPort:   dnsPort,
		APIPort:   apiPort,
		Interface: iface,
		// **节点列表留空**：WARP 模式的前置不是订阅节点，而是 warp-bridge。
		// BuildConfig 在没有节点但有出口时会让出口直接 dialer-proxy 到 bridge，
		// 不建「订阅节点」组（见那边 len(names)==0 的分支）。
		Proxies: nil,
		Group:   "订阅出口",
		Egress:  spec,
		// 0.2.246：系统 VPN 已不再把这些网段排除（forMihomo 早返回），
		// 分流必须在这里表达：用户规则 → bypass-cn（CN 域名/CIDR 直连）→ MATCH。
		RulePolicy: rulePolicy,
		RuleText:   ruleText,
		CNCIDRs:    cnCIDRs,
		CNDomains:  cnDomains,
	})
	if berr != nil {
		closeDup()
		return 0, 0, berr
	}
	if serr := subout.Start(yamlText); serr != nil {
		closeDup()
		return 0, 0, fmt.Errorf("内核启动失败: %w", serr)
	}
	// 代数日志（0.2.224）：后面 mihomo 的 `Closing outdated proxy [warp-base]`
	// 是 GC finalizer 在关**旧一代**的 proxy，不是关当前活跃前置。
	report(fmt.Sprintf("内核配置已应用（第 %d 代）", b.kernelGen.Add(1)))
	// 从这里开始 tun fd 归内核（sing-tun 会在 Shutdown 时 close 它），
	// 我们不再持有副本。
	dupOwned = false
	b.mu.Lock()
	b.subPorts = &subPorts{api: apiPort, mixed: mixedPort, group: "订阅出口"}
	b.mu.Unlock()
	// 心跳与交接探测都按**当前**端口发请求（0.2.177）：每建一颗内核就更新一次，
	// 否则上一个实例的端口会一直被敲（真机 0.2.176 的 59.7s 假失败就是这个）。
	fw.setAPIPort(apiPort)
	if !waitControllerContext(frontCtx, apiPort, 5*time.Second) {
		if frontCtx.Err() != nil {
			return apiPort, mixedPort, frontCtx.Err()
		}
		report("内核 REST API 5s 内未就绪（预热可能失败）")
	}
	addTunTiming()
	// 出站 socket 的「排除出系统 VPN」成败（0.2.159，纯观测）。
	//
	// 数字必须分两层说：**本轮**增量（相对 connectNativeOpenVPNWARPMode 入口的
	// 基线）才是「这次连接新建的 socket 有没有被排除」；括号里的累计数是整个
	// 进程的历史，失败数在首次启动后常驻不变（真机五轮都是 95，成功 87→143），
	// 拿累计数当每轮新增会误读成「一直在失败」。分类按 address 形态区分
	// dial_target / local_bind / loopback / unknown。
	//
	// 0.2.224：保留启动后这一枪，同时在数据面验证/连接结束前（defer）再打一枪。
	// OpenVPN 出口的 dial_target socket 是预热阶段才创建的，只打启动后那一枪
	// 只看到 local_bind（真机 0.2.223：local_bind=2/0，dial_target 未覆盖）。
	reportProtect := func() {
		cur := warp.ProtectStatsSnapshot()
		roundOK := protectDelta(cur.OK, protectBase.OK)
		roundFail := protectDelta(cur.Fail, protectBase.Fail)
		if cur.OK+cur.Fail == 0 {
			return
		}
		classText := formatProtectClassDelta(protectBase.ByClass, cur.ByClass)
		if roundFail > 0 {
			report(fmt.Sprintf(
				"[protect] 出站 socket 排除出 VPN：本轮成功 %d、失败 %d（分类 %s）；累计成功 %d、失败 %d（失败地址 %s）",
				roundOK, roundFail, classText, cur.OK, cur.Fail, protectFailAddr(protectBase, cur)))
		} else {
			report(fmt.Sprintf(
				"[protect] 出站 socket 排除出 VPN：本轮成功 %d、失败 0（分类 %s）；累计成功 %d、失败 %d",
				roundOK, classText, cur.OK, cur.Fail))
		}
	}
	reportProtect()
	defer reportProtect()
	// **交接之后先验一次前置的数据面**（0.2.157）。
	//
	// 不验的代价是真机实测出来的：前置「握手成功但不转发」时，三个中继会各自
	// 用满 32 秒预热窗口然后一起判死（用户等了 41~44 秒、白等一轮），而前置自己
	// 30 秒后才重握手恢复。这里 3 秒 × 3 次（0.2.249 起）就能把这条坏会话挑出来，交给上层
	// 换端点重来。
	if warpBase != nil {
		// 交接数据面探测属于「前置交接」（与 kernel 接管 tun 分开记账）。
		probeStarted := time.Now()
		perr := probeWarpBaseDataPlane(frontCtx, apiPort, fw, func(c context.Context) int {
			return b.waitWarpBaseReady(c, apiPort, report)
		}, report)
		connectTimingFrom(ctx).add(connectStageFront, time.Since(probeStarted))
		if perr != nil {
			return apiPort, mixedPort, perr
		}
		// 交接验过之后开始心跳：出口预热这 32 秒里前置到底还活着没有，
		// 是这一轮日志最需要回答的问题。
		fw.startHeartbeat(ctx, apiPort)
	}
	if verr := b.verifyNativeOpenVPNEgress(ctx, apiPort, mixedPort, cands, ow, fw, report); verr != nil {
		return apiPort, mixedPort, verr
	}
	// 数据面已通：进入替换保护期。真机症状是「连上后 2–4 秒被整份替换，刚验证过
	// 的出口立刻作废」，保护期内任何来路不明的 Start 都会被挡下并打出调用点。
	subout.ProtectEstablished()
	return apiPort, mixedPort, nil
}

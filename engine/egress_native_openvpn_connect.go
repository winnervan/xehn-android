package engine

// 原生 OpenVPN 出口的连接编排（0.2.92）。
//
// 数据面本身由 mihomo 的 `type: openvpn` 出站接管（见 egress_native_openvpn.go
// 与 subout/config.go 的 EgressSpec）。本文件只负责**连接期**的三件事，对应
// 电脑版 connect.go 里 openvpnWarmupWindow 那一套：
//
//	① 懒触发的握手要有人推第一把（warmupOpenVPN）
//	② 握手失败要能换节点（fallback 组 + 显式 Set）
//	③ 换节点时只能动「前置组」，不能动出口组
//
// **为什么①必须有**：mihomo 的 openvpn 出站不在 ApplyConfig 时握手，
// 它在第一次 DialContext 里 `o.run(ctx)` 才开始（adapter/outbound/openvpn.go:301）。
// 而 tun 入站对一次拨号只等 5s，出站自己的 handshake-timeout 是 30s
// —— 所以「刚连上时的前几个请求必然失败」是设计使然，不是故障。
// 电脑版 connect.go:1081 的 warmupOpenVPN 就是为此存在的：反复发请求，
// 每次失败都在推进同一次握手，直到它真的carry 起来。
//
// 不做这一步的后果（电脑版注释原文）："a healthy relay never linked and the
// connect rotated through the whole candidate list reporting handshake timeout"。
//
// ④ 起来之后要把出口 IP / 属地报给界面：原生出口的流量在 mihomo 内部，
// 宿主栈的 /meta 探测看不到它（那是物理网卡），必须经 mixed-port 查一次。

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

const (
	// nativeOpenVPNWarmupWindow 是一个节点拿到多久去完成握手 + 转发第一个字节。
	//
	// 0.2.160：32s → 20s。依据是真机五轮日志（2026-12-12 12:0x）里的**成功**轮次：
	// 从开始连接到「中继预热通过」最慢 15.7s，中继自己那一段通常 <10s；而所有
	// 「32s 内没能开始转发」的中继，后来换掉之后**再也没通过过**（KR家宽59 两个中继
	// 两次尝试都 32s 全灭）。也就是说 32s 里多出来的那 12 秒没有救活过任何一条中继，
	// 只是让用户在失败轮多等 12 秒、并且把「换下一个节点」推迟 12 秒。
	//
	// 并行预热（0.2.137）之后，窗口就是整轮的**总等待上限**（候选同时跑），所以
	// 缩窗直接省在用户身上：失败轮 39.5s → ≈27s。
	nativeOpenVPNWarmupWindow = 20 * time.Second

	// nativeOpenVPNWarmupWindowSolo 是**只有 1 个候选**时的预热窗口（0.2.183）。
	//
	// 并行预热的 20s 是为「谁先到就用谁」服务的：慢的那个还有机会，快的那个
	// 先赢。可只有 1 个候选时不存在「先到」，等满 20s 只等于把失败轮拖长 8 秒。
	//
	// 0.2.182 真机第 2 轮原文：
	//
	//	[tunnel] WARP 模式：OpenVPN 出口候选 1 个（首选 kr-125.141.9.212-50366 + 0 个备选中继）
	//	[tunnel] OpenVPN 出口：中继 kr-125.141.9.212-50366 未能起来（出口在 20s 内没能开始转发: Timeout）
	//	[tunnel] 并行预热全灭，且本轮没有任何出口完成过握手：跳过 mixed-port 复核…
	//	[diag]   连接结束（成功=false） … 耗时=27.2s
	//
	// 12s 的依据：真机里**成功的**握手都在 10s 内完成（`OpenVPN 出口已开始转发（…，16s）`）
	// 那条是 mixed-port 路径的复核，不是这里的首拨。
	nativeOpenVPNWarmupWindowSolo = 12 * time.Second

	// nativeOpenVPNWarmupWindowDead 是**最近失败过**的候选的预热窗口（0.2.162）。
	//
	// 依据是 0.2.160 真机的失败轮：3 中继 31.6s、2 中继 38.4s，而那批候选正是
	// 上一轮刚烧满窗口、已经记进失败记忆的同一批。它们的失败形态是「窗口到了
	// 也没开始转发」，不是「这次运气差」，再给满 20s 只是把同样的死法重放一遍。
	//
	// 8s 的取值下限来自**成功轮**的实测：开始连接到「中继预热通过」最快 6.5s，
	// 中继自己那一段通常 <10s。也就是说 8s 足够任何一条健康中继在最顺的情况下
	// 自证；给不够就说明它本来也要靠运气。
	//
	// 效果：失败轮从 ≈31s 压到 ≈12s（列表都不健康时），而健康候选仍享满窗口。
	//
	// **0.2.210：8s → 11s。** 那个 6.5s 是「最快的一次」，拿它当下限等于只给
	// 顺风局留余量。真机 2026-12-16 07:1x 的日志里，**成功轮**的中继预热是这样：
	//
	//	[tunnel] OpenVPN 出口：中继 th-183.88.11.66-1195 预热通过（第 1 个候选先到）
	//	[vpn] 连接中…已等待 10s（点断开可随时取消）
	//	[tunnel] OpenVPN 出口：中继 th-27.130.22.25-56987 预热通过（第 3 个候选先到）
	//
	// 第 3 个候选正好在 10s 左右才通过 —— 8s 的窗口它必然失败。同一份日志里
	// **35 次失败卡在 8s**、17 次卡在 20s，短窗已经把大部分候选提前判死。
	// 11s 的锚点取 `nativeOpenVPNWarmupWindowSolo`（12s）之下：既能覆盖 8–10s
	// 的正常预热，又仍然比满窗短一截。
	nativeOpenVPNWarmupWindowDead = 11 * time.Second

	// nativeWarmupTotalBudget 是候选并行握手的**总预算**（0.2.234 定 8s）。
	//
	// 0.2.239：8s → 13s（连接困难审计建议）。8 秒截断会误杀 8–12s 才握上手的
	// 节点，也让 openvpnWarmupWorthMarking（>11s）恒为 false、坏节点不被降权。
	// 所有候选仍共享这一个 deadline：到点取消其余预热，直接失败换下一轮。
	nativeWarmupTotalBudget = 13 * time.Second

	// nativeWarmupConcurrency 是候选握手同时进行的路数（0.2.239）。
	//
	// 0.2.232 起是「所有渲染候选一起上」（16 路）；同时发起 16 条 OpenVPN
	// 握手会自造拥塞/丢包，也更易触发 AUTH_FAILED（同源并发登录）。现在改成
	// 5 路滑动窗口：有候选失败就补下一个，最多同时 5 条，总预算 13s。
	nativeWarmupConcurrency = 5

	// nativeMixedPortRecheckWindow：总预算用尽后，若有「已握手且无反复重握手」
	// 的出口证据，再给 mixed-port 一个 3 秒复核窗口（0.2.239）——delay 接口
	// 测不出不等于链路不通。
	nativeMixedPortRecheckWindow = 3 * time.Second

	// nativeOpenVPNWarmupReqTimeout 是单次预热请求的上限。
	//
	// —— 以下是「预热通过之后按实测速度挑一条」的参数（0.2.203）——
	//
	// 依据：真机 0.2.201 日志四轮**全部**是「点选的先输、备选中继跑赢」
	// （第 3/3/3/2 个候选先到），而胜出者只保证「最先握上手」，跟吞吐无关：
	//
	//	第1轮 第3个先到 → 226 KB/s
	//	第2轮 第3个先到 → 169 KB/s
	//	第3轮 第3个先到 → 281 KB/s
	//	第4轮 第2个先到 → 2600 KB/s
	//
	// 差了一个数量级。用户已确认「连接时间多几秒可以接受」，所以改成：
	// 先收集几条预热通过的候选，各量一小段速度，再挑最快的那条。

	// nativeFrontMinSpeedBps / nativeFrontSpeedTries 是**前置（WARP）端点**的
	// 速度地板与最多实测几个候选（0.2.206）。
	//
	// 地板原来是 400 KB/s，而整条链的速度上限**就是前置自己**：出口中继跑在前置
	// 里面，前置慢则一切慢。真机 0.2.205 日志（2026-12-15 21:0x）把这个代价写得
	// 很清楚 —— 同一个端点池（29 个候选）里测出过 2287 KB/s，可引擎接受了第一个
	// 「达标」的慢端点，于是整轮被钉死：
	//
	//	8.6.112.122:2408 上游实测 ≈416 KB/s，达标        ← 只比地板高 16 KB/s
	//	[selfcheck] egress=384KB/s tunnel=193KB/s verdict=forward_slow
	//
	// 那一轮最终 egress 384 / tunnel 193，而池子里有 2287 KB/s 的端点。
	// 这和出口中继的「谁先达标用谁」是同一个毛病，只是发生在下一层。
	//
	// 提到 800 KB/s（≈6.4 Mbps）之后：低于它的端点不会被当成终点，引擎会按
	// speedTries 多测一个再挑 —— 这个「挑最快的」逻辑本来就在 warp.Dial 里
	// （`没有端点达到地板，改用最快的那个`），只是地板太低让它永远走不到。
	//
	// 为什么敢提：① warp.Dial 在所有测过的端点都不达标时会**回退到最快的那个**
	// 再握手，所以提高地板不会导致连不上，只多花一次实测（≈2s，上限 6s）；
	// ② 预算烧到 2/3（且 ≥20s）后 speedFloorRelaxed 会主动放宽，慢网不会一直抽奖；
	// ③ Psiphon 那条路的同类地板是 1.5 MB/s，800 KB/s 仍比它宽松。
	nativeFrontMinSpeedBps = 800_000
	nativeFrontSpeedTries  = 2

	// nativeRelayRankWarmup / Window / Budget 是给**单条**候选量速的三段参数。
	//
	// 0.2.230 起它只用于**连接成功后的后台记录**（measureRelayedSpeedBackground）：
	// 连上之后在后台量一次当前出口、只写一行日志，不参与选路、不阻塞连接。
	// 之前它还被用于连接期的「按实测速度挑一条」（rankWarmedRelays，已删除）。
	// 用比通用测速更短的预热与采样窗把代价压下来：
	// 400ms 预热 + 1.2s 采样，稳态中位数照样能把「169 KB/s」和「2600 KB/s」分开。
	//
	// **budget 必须大于 warmup + window + 建连时间**（0.2.204）。
	//
	// 0.2.203 给的预算是 2.5s，而通用测速固定 800ms 预热 + 2s 采样 = 2.8s ——
	// 预算比这两段还小，于是每条候选都在「预热刚结束、采样刚开始」时被 deadline
	// 掐掉，理由写成「测速被取消」。真机 0.2.203 第 3 轮两条候选同一个死法：
	//
	//	候选 1/2 jp-219.104.134.176-26080 量不出速度（测速被取消），跳过
	//	候选 2/2 jp-116.91.131.186-4528 量不出速度（测速被取消），跳过
	//
	// 不但没挑成，这两条**已经通过预热**的健康中继还被记进了失败记忆。
	//
	// **0.2.224：原来的 4s 还是不够。**
	//
	// 真机 0.2.223（v0.2.223 日志）里同一条消息又出现了：一条候选量出 365 KB/s，
	// 另两条连续「测速被取消」，最后退回第一条通过。原因是预算只按「出口已预热、
	// 建连约 200ms」估（400ms + 1.2s + 700ms ≈ 2.3s，4s 够），但实际
	// MeasureViaLocalSocksTuned 的拨号/TLS 用的是 speedProbeConnectTO=5s ——
	// 经 SOCKS 建连 + TLS 握手本身就可能吃掉 2–4s，4s 总预算在预热/采样等待里
	// 就耗尽了。8s 覆盖「5s 建连上限 + 400ms 预热 + 1.2s 采样」并留余量。
	//
	// 预算只在失败时才被耗尽（成功时采样窗走完就返回），所以放大到 8s 不增加
	// 正常耗时，只把慢候选/失败情形兜住。用例
	// TestRelayRankBudgetCoversProbeStages 同时钉住这些下界。
	nativeRelayRankWarmup = 400 * time.Millisecond
	nativeRelayRankWindow = 1200 * time.Millisecond
	nativeRelayRankBudget = 8000 * time.Millisecond

	// nativeRelayRankStreams 是量速的并发流数（与出口测速一致）。
	nativeRelayRankStreams = 4

	//
	// 必须**大于**出站自己的握手上限才有效：4s 会让每次请求都在握手中间被取消，
	// 重试又从零开始，健康的中继永远握不上（电脑版原注释记录了这个坑，
	// 当时现象正是"整份候选列表都报握手超时"）。
	nativeOpenVPNWarmupReqTimeout = 12 * time.Second

	// nativeOpenVPNWarmupRetryGap 是两次预热请求的间隔。
	nativeOpenVPNWarmupRetryGap = time.Second

	// nativeEgressConfirmWindow / Try / Gap 是「数据面复核」的重试节奏（0.2.152）。
	//
	// 为什么要窗口而不是一次性：刚切完出口组时链路可能正在软重置
	// （`OpenVPN link closed while reading packet … wait for soft reset`），
	// 一次性探测命中重置窗口就判死一个健康中继 —— 真机 2026-12-11 20:5x 那批
	// 「握手成功但数据不通」的候选里至少有一个，第二次连接跑到了 969 KB/s。
	//
	// 12s / 3s / 4s：窗口内最多 4 次探测，总代价比换一个中继（~30s）小得多。
	nativeEgressConfirmWindow = 12 * time.Second
	nativeEgressConfirmTry    = 4 * time.Second
	nativeEgressConfirmGap    = 3 * time.Second

	// nativeEgressVerifyQuick 是原「出口校验先放行」的预算（0.2.232）：
	// 连接期同步等 trace 最多 1s，等不到就放行、由 markNativeEgressReady 后台补校验。
	// 0.2.240 起连接期不再同步等（两次成功轮都 100% 卡满 1s），改为一律异步。
	nativeEgressVerifyQuick = time.Second
)

// errCandidateWarmupBudget 是「候选并行握手的 8 秒总预算用尽」的哨兵错误。
// 调用方按普通失败处理（换下一轮），**不能**当成前置问题去重试同一个前置。
var errCandidateWarmupBudget = errors.New("候选握手总预算用尽")

// candidateWarmupSummary 是「候选握手总预算到点」那一刻的候选局面（0.2.248）。
//
// 0.2.247 真机：3/6 次首轮把 13s 预算耗满（候选握手分项 12.25–13.0s），次轮
// 却 4.5–6.1s 就过，前置心跳 164–250ms 都健康。要回答的第一个问题是
// 「R1 试了哪些候选、各是什么失败、R2 是不是同一批」—— 只有一句「预算用尽」
// 看不出来，所以把候选数、并行路数与失败节点摘要带进那行日志。
type candidateWarmupSummary struct {
	candidates int      // 本轮候选总数（tasks）
	spawned    int      // 本轮起了几路并发（= 实际发射的候选数）
	passed     int      // 预热通过的候选数
	failed     []string // 失败候选摘要，形如 "kr-1.2.3.4-443: Timeout"
}

// describe 把失败候选压成一行（最多列 6 个，其余只报数量）。
func (s candidateWarmupSummary) describe() string {
	if len(s.failed) == 0 {
		return "还没有候选返回失败"
	}
	const maxList = 6
	shown := s.failed
	if len(shown) > maxList {
		shown = shown[:maxList]
	}
	out := strings.Join(shown, "；")
	if len(s.failed) > maxList {
		out += fmt.Sprintf("；等共 %d 个", len(s.failed))
	}
	return out
}

// candidateWarmupBudgetError 把预算到点转成对外错误：父 ctx 自己取消就
// 原样返回取消原因，否则打印一行预算用尽日志并返回哨兵错误。
func candidateWarmupBudgetError(parent context.Context, budget time.Duration, sum candidateWarmupSummary, report func(string)) error {
	if parent != nil && parent.Err() != nil {
		return parent.Err()
	}
	if report != nil {
		report(fmt.Sprintf(
			"OpenVPN 出口：候选握手总预算 %s 用尽（没有候选在窗口内通过）："+
				"本轮候选 %d 个，已并行 %d 路，预热通过 %d 个，失败 %d 个：%s —— "+
				"本轮直接失败、换下一轮（不再等满单个候选窗口）",
			budget, sum.candidates, sum.spawned, sum.passed, len(sum.failed), sum.describe()))
	}
	return fmt.Errorf("候选握手总预算 %s 用尽（OpenVPN 中继未能在预算内通过握手）：%w",
		budget, errCandidateWarmupBudget)
}

// frontHealthyForTCP 报告这一轮前置是否健康（0 次内核自报重握手、不算抖）。
//
// 0.2.241（审计 P1）：只有「前置健康 + 候选全灭/预算用尽」才是节点或传输的结论，
// 才值得下一轮优先 TCP 中继；前置自己坏时优先 TCP 只会把下一轮也赌死。
func frontHealthyForTCP(fw *frontWatch) bool {
	if fw == nil {
		return true
	}
	return fw.rawFlapsNow() == 0 && !fw.laggy()
}

func nativeCandidateBudget(ctx context.Context) time.Duration {
	budget := nativeWarmupTotalBudget
	if deadline, ok := ctx.Deadline(); ok && ctx.Value(nativeRoundStartKey{}) != nil {
		// /delay 通过后还要切换出口组（0.2.240 起出口校验已异步，不再预留 1s）。
		left := time.Until(deadline) - 100*time.Millisecond
		if left < budget {
			budget = left
		}
	}
	return budget
}

// fetchEgressTrace 取出口 trace：正常走 subout.FetchTraceViaIP（经 mixed-port 打
// 1.1.1.1 的字面 IP trace），测试可用 b.egressTraceFn 替换。
func (b *warpBackend) fetchEgressTrace(ctx context.Context, mixedPort int, timeout time.Duration) (subout.TraceInfo, error) {
	if b != nil && b.egressTraceFn != nil {
		return b.egressTraceFn(mixedPort, timeout)
	}
	return subout.FetchTraceViaIPContext(ctx, mixedPort, timeout)
}

// egressProbeURLs 是「出口能不能过数据」的探测目标，**按顺序轮换**（0.2.150）。
//
// 全部用字面 IP：出口还没起来时，解析域名本身要经这条出口，是先有鸡还是先有蛋。
// 而 0.2.149 及之前用的 http://1.1.1.1/ 有一个结构性问题（2026-12-11 实测）：
// Cloudflare 在 80 端口对 `/`、`/cdn-cgi/trace`、`/generate_204` **任何路径**
// 都回 301 → https://1.1.1.1/。探测端跟随跳转，第二跳要连 443；中继不放行
// 443 到 1.1.1.1 时就稳定复现
//
//	warp-base failed to get the second response from http://1.1.1.1/:
//	Head "http://1.1.1.1/": context deadline exceeded
//
// 一个健康的中继因此被判死（「握手成功但数据不通」那批候选里就有这种）。
//
// 轮换而不是只留一个：443 到 1.1.1.1 被中继拦掉时，最后那条明文 HTTP 仍能
// 在「80 通、443 不通」的链路上走通（跳转目标不通只是慢，不是错）。
// **0.2.168：目标不能全压在 Cloudflare 一家身上。**
//
// 真机 0.2.167（连续三轮，每轮三个中继同时全灭）：
//
//	[tunnel] [front] 前置心跳 2/2 通（最长连续失败 0 次），内核自报重握手 0 次
//	[tunnel] [mihomo] [OpenVPN](openvpn-exit) handshake complete: prefixes=[10.211.1.61/32]
//	[tunnel] OpenVPN 出口：中继 th-27.130.22.25-9883 未能起来（出口在 20s 内没能开始转发: Timeout → https://1.1.1.1/）
//	[tunnel] OpenVPN 出口：中继 jp-193.114.24.199-1195 未能起来（20s 内… Timeout → https://1.1.1.1/）
//	[tunnel] OpenVPN 出口：中继 jp-133.32.132.188-8239 未能起来（20s 内… Timeout → https://1.1.1.1/）
//
// 注意两件事：**OpenVPN 握手是成的**（`handshake complete`），前置心跳也全通，
// 可三个中继一起被判「没能开始转发」。而三个目标（trace / https://1.1.1.1/ /
// http://1.1.1.1/）**指向的是同一台服务器**。
//
// 也就是说：只要节点的防火墙把 1.1.1.1（Cloudflare 公共 DNS）拦掉，三个目标
// 会一起失败，一个完全健康的中继就被判死。VPN Gate 上的家宽节点经常有这类
// 策略（家长控制 / 运营商 QoS / 本地 DNS 劫持），这不是罕见情况。
//
// 而且窗口根本轮不到第三个目标：满窗 20s = 第 1 次 15s + 第 2 次 7s，只够跑
// 两次；短窗 8s 只够跑一次。**所以真正起作用的只有前两个目标，而它们全是
// 1.1.1.1。** 换 ASN 必须放在第 2 位，否则永远试不到。
//
// 选目标的三条硬要求：字面 IP（出口没起来时 DNS 是死结）、TLS 证书 SAN 覆盖
// 该 IP（浏览器/Go 的校验要过）、对任意路径都给响应（不依赖具体 URL 语义）。
var egressProbeURLs = []string{
	subout.TraceURLByIP,      // ① Cloudflare 443：一次握手 + 200，无第二跳，最快
	"https://8.8.8.8/",       // ② Google 443：**换 ASN**，证书 SAN 含 8.8.8.8
	"http://1.1.1.1/",        // ③ Cloudflare 80：兜「80 通 443 不通」的中继
	"http://8.8.8.8/",        // ④ Google 80：同样换 ASN，且明文一跳
	"http://9.9.9.9/",        // ⑤ Quad9 80：第三个 ASN，抗单点封锁
	"http://208.67.222.222/", // ⑥ OpenDNS 80：第四个 ASN
}

// egressProbeURL 返回第 attempt 次尝试该用的目标（0 起）。
func egressProbeURL(attempt int) string {
	if len(egressProbeURLs) == 0 {
		return subout.TraceURLByIP
	}
	if attempt < 0 {
		attempt = 0
	}
	return egressProbeURLs[attempt%len(egressProbeURLs)]
}

// nativeEgressAltCount 是一次连接里除首选外还渲染几个备选中继。
//
// **0.2.216：2 → 4（一轮并行预热 3 条 → 5 条）。**
//
// 定 2 的老理由是「连接期最多试 3 个节点（老路径同口径）」。可预热从 0.2.137 起
// 就是**并行**的（`verifyNativeOpenVPNEgress` 给每个候选起一个 goroutine，窗口按
// 候选各算），所以「多渲染两条」并不增加失败轮的时长 —— 三条全灭与五条全灭都是
// 一个窗口。真正增加的是「这一窗口里有几条中继在被试」。
//
// 真机 2026-12-17 11:1x（0.2.215）与 08:0x（0.2.214）两份日志：12 次、5 次
// `出口在 20s 内没能开始转发`，每次都是**同一批 3 条**中继在窗口里团灭：
//
//	[tunnel] 中继 jp-133.106.34.75-42295 未能起来（出口在 20s 内没能开始转发: Timeout）
//	[tunnel] 中继 jp-118.109.182.38-1605 未能起来（出口在 20s 内没能开始转发: Timeout）
//	[tunnel] 中继 jp-219.104.130.116-27073 未能起来（出口在 20s 内没能开始转发: Timeout）
//	[tunnel] 并行预热全灭，且本轮没有任何出口完成过握手：跳过 mixed-port 复核
//
// 而同国候选池有 24 个、App 已经按 OPENVPN_GROUP_CAP 交了 10 个进来（0.2.212）——
// 剩下的候选**一次都没被试过**，只能靠用户再点一次连接才轮到。
//
// 0.2.230：并行宽度 5 → 8（用户要求「最多 8 个候选同时握手」）。预热本来就是同时
// 跑的，加宽不增加失败轮时长；成功路径同时改成「第一条预热通过就做出口校验、
// 通过即用」，不再等其余候选、不再测速排名。
//
// 0.2.232：并行宽度 8 → 16（用户要求）。首个通过者立即用、其余预热取消，不改。
//
// 0.2.240：16 → 8（审计建议：真机两次都在 5–6s 内胜出，8 个候选足够；
// 并发仍是 5 路滑动窗口，省掉其余候选的 goroutine 开销）。
const nativeEgressAltCount = 7

// nativeEgressCandidates 是一次连接里渲染进配置的出口候选。
type nativeEgressCandidates struct {
	// Spec 是交给 subout.BuildConfig 的出口定义（含备选）。
	Spec *subout.EgressSpec
	// NodeIDs 与渲染顺序一一对应：NodeIDs[0] = 首选，[1..] = 各备选。
	//
	// **保存 ID 而不是名字**：换节点要动的是「出口组里选哪个出口」，
	// 而「记录哪个节点在跑」用的是 VPN Gate 的节点 ID（失败记忆、界面显示
	// 都按 ID）。两者必须分开存，混用就是 0.2.92 修掉的那个 bug。
	NodeIDs []string
}

// buildNativeOpenVPNEgress 从候选节点里挑出前几个**配置可用**的，渲染成出口。
//
// 「能用」只判配置层面（.ovpn 能解析、有 remote / 内联 ca、dev=tun）——
// 真正的连通性交给内核的懒握手 + warmupNativeOpenVPN 验证。这里不做任何
// 网络探测：订阅模式下此刻系统 VPN 已经建立、本进程 socket 被排除在 VPN 外，
// 探测只能打到物理网卡，证明不了出口。
//
// 一次渲染多个（首选 + nativeEgressAltCount 个备选）而不是只渲染一个，
// 是为了让「换中继」不必重建配置 —— 依据见 subout 里 egressAltSuffix 的注释。
func (b *warpBackend) buildNativeOpenVPNEgress(
	ids []string, frontMTU int, report func(string),
) (*nativeEgressCandidates, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("OpenVPN 出口已开启，但没有可用的节点配置" +
			"（到设置 → OpenVPN 出口 → 刷新节点列表）")
	}
	capMTU := nativeOpenVPNMTUFor(frontMTU)
	want := 1 + nativeEgressAltCount
	var lastErr error
	// 先把**能用的**候选全部解析出来（按传输类型排序要用到 proto，0.2.189），
	// 再按「要不要优先 TCP」挑前 want 个。
	//
	// 以前是一边解析一边收工：拿满 3 个就 break —— 于是 Kotlin 把 udp 排前面之后，
	// tcp 中继永远进不了这三个名额。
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
		// 先单独校验一次能不能作为原生出口（dev=tun、有 ca、有 remote），
		// 免得把一个注定失败的配置塞进备选列表。
		if _, err := nativeOpenVPNProxy(cfg, capMTU); err != nil {
			lastErr = fmt.Errorf("节点 %s 不能作为原生出口: %w", id, err)
			report(lastErr.Error())
			continue
		}
		parsed = append(parsed, egressCandidate{id: id, cfg: cfg})
	}
	// 0.2.234：App 交来的候选不足 16 个时，从节点池补满再排序/预热。
	// 同国优先、不够再跨区，补入数量与跨区数量写日志留档。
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
	// 上一轮全灭 → 本轮优先 TCP 传输（0.2.189）。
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
	reportOpenVPNMTU(frontMTU, capMTU, cfgs[0].Proto, report)
	spec, err := nativeOpenVPNEgressWithAlts(cfgs[0], cfgs[1:], false, frontMTU)
	if err != nil {
		return nil, err
	}
	return &nativeEgressCandidates{Spec: spec, NodeIDs: nodeIDs}, nil
}

// reportOpenVPNMTU 把 MTU 的账打进日志 —— 排查「连上了但只有几百 KB/s」时，
// 这一行能直接看出外层包会不会分片。
func reportOpenVPNMTU(frontMTU, capMTU int, proto string, report func(string)) {
	if report == nil {
		return
	}
	front := frontMTU
	if front <= 0 {
		front = nativeOpenVPNFrontMTUDefault
	}
	if normalizeOVPNProto(proto) != "udp" {
		tunMTU := capMTU
		if tunMTU <= 0 {
			tunMTU = nativeOpenVPNMTUFor(front)
		}
		report(fmt.Sprintf(
			"出口 MTU：前置 %d（TCP 中继内层不压 MTU，内核默认 1500；外层按前置 %d，tun %d）",
			front, front, tunMTU))
		return
	}
	if capMTU <= 0 {
		report(fmt.Sprintf("出口 MTU：前置 %d 太小，不压出口 MTU（分片风险高，建议改用 TCP 中继）", front))
		return
	}
	report(fmt.Sprintf("出口 MTU：前置 %d − 封装 %d = %d（外层满包 %d ≤ %d，不分片）",
		front, nativeOpenVPNUDPOverhead, capMTU, capMTU+69, front))
}

// egressCandidate 是一份解析好的候选（0.2.189）。
type egressCandidate struct {
	id  string
	cfg warp.OpenVPNConfig
}

// orderCandidatesByProto 把 TCP 传输的候选提到前面（wantTCP=true 时），其余保持原序。
// 纯函数，便于用例钉住。
//
// 为什么需要：Kotlin 侧 `udpFirst` 把 udp 节点排在 24 个候选的最前面，引擎只取前 3 个
// —— TCP 传输的中继**从来没被试过**。而 0.2.185/0.2.186 真机都出现「3 个 udp 中继
// 全灭、零握手」，而同期开始前同一 WARP 前置的 **TCP/HTTPS 一路都通**（抓列表、
// 测上游速度都成功）。全灭之后给 TCP 一次机会，是这类时段唯一的自救路。
func orderCandidatesByProto(list []egressCandidate, wantTCP bool) []egressCandidate {
	if !wantTCP || len(list) < 2 {
		return list
	}
	tcp := make([]egressCandidate, 0, len(list))
	rest := make([]egressCandidate, 0, len(list))
	for _, c := range list {
		if warp.NormalizeOpenVPNProto(c.cfg.Proto) == "tcp" {
			tcp = append(tcp, c)
		} else {
			rest = append(rest, c)
		}
	}
	if len(tcp) == 0 || len(rest) == 0 {
		return list
	}
	return append(tcp, rest...)
}

// nativeWarmupWindowFor 按候选数给预热窗口（0.2.183）。纯函数，便于用例钉住。
//
//	候选数 ≥ 2 → 20s（并行，谁先到用谁；慢的还有机会）
//	候选数 = 1 → 12s（不存在「先到」，等满 20s 只是把失败轮拖长）
//
// 0.2.234 起调用点还会用 nativeWarmupTotalBudget（8s）截断这个窗口：这里
// 只表示「单个候选最多愿意等多久」，整轮并行握手不会超过 8 秒。
func nativeWarmupWindowFor(candidates int) time.Duration {
	// **单候选不再给短窗**（0.2.211）。
	//
	// 0.2.183 把单候选的窗口压到 12s（`nativeOpenVPNWarmupWindowSolo`），理由是
	// 「只有一个候选时不存在『谁先到』，等满 20s 只等于把失败轮拖长」。那个理由
	// 只在「这个候选反正要失败」时成立 —— 它忽略了另一半：**单候选一旦超时，
	// 整轮就是彻底失败**，没有第二个候选能接。
	//
	// 而 0.2.160 定 20s 的依据正是「成功轮次从开始连接到『中继预热通过』最慢
	// **15.7s**」。12s 的窗口比这个观测值还短，等于结构上就允许丢掉一条本该
	// 成功的节点。
	//
	// 真机 2026-12-16 08:0x（0.2.210）就是这样死的：
	//
	//	[tunnel] WARP 模式：OpenVPN 出口候选 1 个（首选 kr-183.101.245.95-44110 + 0 个备选中继）
	//	[tunnel] 中继 kr-183.101.245.95-44110 未能起来（出口在 12s 内没能开始转发: Timeout）
	//	[engine] 连接失败: 试了 1 个 OpenVPN 中继都没能开始转发
	//
	// 该轮前置上游 5525 KB/s、心跳正常，纯粹是窗口不够。
	//
	// 代价：单候选的失败轮从 12s 变 20s（多等 8s）。但「多等 8 秒」和「整轮失败、
	// 用户再点一次」相比是便宜的 —— 而且这个窗口只对**唯一**的候选生效，
	// 多候选的并行预热行为一点没变。
	_ = candidates
	return nativeOpenVPNWarmupWindow
}

// openvpnAuthFailed 报告这一段内核错误是不是「凭据被拒」。
//
// 真机 0.2.182 原文（每轮都能见到 1–2 次）：
//
//	[tunnel] [mihomo] [TCP] dial 订阅出口 (match Match/) 198.18.0.1:57500 --> obus-dc20123-cn.heytapmobi.com:443
//	         error: make OpenVPN handshake: openvpn authentication failed: AUTH_FAILED
//
// 这和超时是两个意思：超时是「还没答」，AUTH_FAILED 是「答了，拒绝你」。
// 对它的正确反应是**立刻放弃这个候选**，而不是在窗口里等着再问八遍。
func openvpnAuthFailed(msg string) bool {
	return strings.Contains(msg, "AUTH_FAILED") ||
		strings.Contains(msg, "authentication failed")
}

// warmupNativeOpenVPN 反复触发出口出站的拨号，直到它真的能转发一个请求。
//
// 成功即返回 nil；窗口内一直失败返回最后一次错误（调用方据此换节点）。
// 取消（用户点断开）立刻返回 ctx 的错误，不拖住收尾流程。
//
// **0.2.98 起优先走内核 API**（`/proxies/{name}/delay`），而不是「经 mixed-port
// 发 HTTP 请求」。这不是为了好看，是因为两条路的**判据完全不同**：
//
//	mixed-port 请求：mihomo 的入站给一次拨号 5s（C.DefaultTCPTimeout），
//	                 并且 retry(10 次) 会在这个 5s 里反复重拨。真机日志里
//	                 「每次恰好 5 秒、32 秒窗口一次都没成功」就是它 ——
//	                 一次都等不满，握手再健康也可能被判死。
//	API delay：      超时由**我们**传（15s），只拨一次，失败时还能把内核的
//	                 原始错误文本拿回来（"openvpn authentication failed"、
//	                 "UDP is not supported" 之类）。
//
// 而且 delay 用的目标是**字面 IP**（见 egressProbeURLs），绕开 DNS：
// 出口还没起来时，解析一个域名本身就要经这条出口，那是一个先有鸡还是先有蛋
// 的死结，只会把失败伪装成「握手超时」。
//
// 目标在每次探测之间**轮换**（0.2.150）：单一目标一旦被链路结构性地掐死
// （比如 1.1.1.1 的 80 端口一律 301 到 443，而中继不放行 443），
// 健康的中继会被整窗判死，而换一个目标就能证明它其实能过字节。
func (b *warpBackend) warmupNativeOpenVPN(
	ctx context.Context, apiPort, mixedPort int, exitName, label string,
	report func(string),
) error {
	return b.warmupNativeOpenVPNWindow(ctx, apiPort, mixedPort, exitName, label,
		nativeOpenVPNWarmupWindow, report)
}

// warmupNativeOpenVPNWindow 是 warmupNativeOpenVPN 的显式窗口版本（0.2.162）。
//
// 窗口是可变量：最近失败过的候选只给 nativeOpenVPNWarmupWindowDead。
// 并行预热时窗口就是**每个候选各自**的等待上限，缩窗直接省在用户的失败轮上。
func (b *warpBackend) warmupNativeOpenVPNWindow(
	ctx context.Context, apiPort, mixedPort int, exitName, label string,
	window time.Duration, report func(string),
) error {
	if window <= 0 {
		window = nativeOpenVPNWarmupWindow
	}
	// 先等**前置**（warp-base）真的能过数据，再去拉 OpenVPN 出口（0.2.132）。
	//
	// 真机证据（2026-12-10 22:5x，0.2.131）：同一个节点 jp-122.222.94.18
	// 第一次「出口在 32s 内没能开始转发（Timeout）」，用户重连第四次 **7.7s 就成功**。
	// 差别不在节点，在时序：mihomo 刚起，warp-base 的 wireguard 还在握手/建链，
	// 而 openvpn 出站一旦拨号失败就停在死态（后续探测再快也救不回来）。
	// 独立预热才需要等前置；并行预热入口已经统一做过。
	b.waitWarpBaseReady(ctx, apiPort, report)
	if apiPort > 0 && exitName != "" {
		err, unavailable := b.warmupNativeViaAPI(ctx, apiPort, exitName, label, window, report)
		if err == nil {
			return nil
		}
		if !unavailable {
			return err
		}
		report("出口 delay API 不可用，改用 mixed-port 探测…")
	}
	return b.warmupNativeViaMixedPort(ctx, mixedPort, label, window, report)
}

// warpBaseProxyName 是 mihomo 配置里前置出站的名字（与 subout/config.go 的
// warpBaseName 必须一致；那边未导出，这里单独写一份并加测试守住）。
const warpBaseProxyName = "warp-base"

// waitWarpBaseReady 至多等 2.5s，返回已验证的 /delay，0 交给有界的交接探测复核。
//
// 为什么不能省：openvpn 出站起的 goroutine 只会在**第一次**尝试时拨号，失败后
// 就停在死态，所以仍需在并行出口之前确认前置可用。
//
// waitWarpBaseReadyPerTryMs 是就绪轮询里**每一次**探测的预算（0.2.244）。
//
// 0.2.250：这里取 2500ms（0.2.244 的 2000 → 0.2.249 的 3000 → 现在的 2500）。
// 2.4s 内完成的一次连续通过要保住，同时把「死轮」成本压回 ~4.5s：
// 0.2.249 的 3s 窗口 + 心跳 2.7s 会把失败轮拖到 ~5.7s，而真机健康握手 1.4–1.7s、
// 最慢的完成样本 ~2.4s，2.5s 已覆盖；剩下的交给 2000ms 的心跳探测。
//
// 0.2.244 的教训（不要再往回缩）：曾把它降到 700ms，冷启 1.5–1.7s 的握手被连掐
// 三次，成功率 5/5 → 3/5。1700–1731ms 是真实握手时长，不是探测粒度。
const waitWarpBaseReadyPerTryMs = 2500

// warpBaseReadyWindow 是 waitWarpBaseReady 自己的等待窗（0.2.250：2.5s）。
const warpBaseReadyWindow = 2500 * time.Millisecond

// clipLogMsg 把错误文本截到 120 字符内：日志一行别被整串 goroutine/网络错误撑爆。
func clipLogMsg(s string) string {
	const max = 120
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func (b *warpBackend) waitWarpBaseReady(parent context.Context, apiPort int, report func(string)) int {
	if apiPort <= 0 {
		return 0
	}
	ctx, cancel := context.WithTimeout(parent, warpBaseReadyWindow)
	defer cancel()
	started := time.Now()
	attempt := 0
	lastErr := ""
	for ctx.Err() == nil {
		// 轮换目标：前置（warp-base）是这条链上最容易被「目标自己跳转」冤枉的一环
		// —— 握手本身就要 1.5–1.7s，跳转带来的第二跳直接把它耗光（0.2.150）。
		_, delay, perr := subout.ProbeProxyDelayContext(ctx, apiPort, warpBaseProxyName,
			egressProbeURL(attempt), waitWarpBaseReadyPerTryMs)
		attempt++
		if perr == nil && delay > 0 {
			// 0.2.244：把轮询次数、单次预算、前几次没测出的原因一起带出来 ——
			// 只有「%ds」时，1731ms 到底是「一次挂满窗」还是「十几次快速失败」
			// 看不出来，而这两者的下一刀完全不同。
			if spent := time.Since(started); spent >= time.Second {
				extra := ""
				if attempt > 1 {
					extra = fmt.Sprintf("，轮询 %d 次，单次预算 %dms，前 %d 次未成：%s",
						attempt, waitWarpBaseReadyPerTryMs, attempt-1, clipLogMsg(lastErr))
				}
				report(fmt.Sprintf("前置就绪（warp-base 可过数据，%dms%s）", spent.Milliseconds(), extra))
			}
			return delay
		}
		if perr != nil {
			lastErr = perr.Error()
		} else if lastErr == "" {
			lastErr = "内核回 0ms（未测出延迟）"
		}
		select {
		case <-ctx.Done():
		case <-time.After(150 * time.Millisecond):
		}
	}
	// 0.2.244：等满窗口也留一行 —— 否则调用方的「就绪等待 1731ms」在日志里没有落点，
	// 只能靠 subtract 整个交接探测去猜。
	report(fmt.Sprintf("前置就绪等待未成（%dms，轮询 %d 次，单次预算 %dms，最后一次：%s）",
		time.Since(started).Milliseconds(), attempt, waitWarpBaseReadyPerTryMs, clipLogMsg(lastErr)))
	return 0
}

// warmupNativeViaAPI 用内核的 /proxies/{name}/delay 拉一次真实转发。
//
// 返回值 unavailable=true 表示「这个接口用不了」（连不上/404），调用方应该
// 回落到 mixed-port；否则 err 就是这次出口的真实失败原因。
func (b *warpBackend) warmupNativeViaAPI(
	ctx context.Context, apiPort int, exitName, label string, window time.Duration,
	report func(string),
) (err error, unavailable bool) {
	if window <= 0 {
		window = nativeOpenVPNWarmupWindow
	}
	// 单次预算 15s：VPN Gate 的握手实测 4.8–12.5s（见 handshakeWindow 注释），
	// 15s 能覆盖健康节点的长尾，又不会把一个死节点拖满整个窗口。
	const perTry = 15 * time.Second
	// 第二次起只给 7s（0.2.152）：第一次探测已经把「握手要多久」花掉了，
	// 之后每一次都只是一次请求 —— 留 15s 反而让 32s 的窗口只够跑两次，
	// 轮换的三个目标里有一个根本没机会被试到。7s 让窗口能覆盖全部三个目标。
	const perTryAfterFirst = 7 * time.Second
	deadline := time.Now().Add(window)
	started := time.Now()
	tries := 0
	var lastMsg string
	for time.Now().Before(deadline) {
		if cerr := ctx.Err(); cerr != nil {
			return cerr, false
		}
		tries++
		probeURL := egressProbeURL(tries - 1)
		budget := perTry
		if tries > 1 {
			budget = perTryAfterFirst
		}
		// 探测预算不得超过窗口剩余（0.2.162）。
		//
		// 没有这一条，短窗就是摆设：窗口 8s 而第一次探测给 15s，实际会等 15s
		// 才回到循环条件 —— 失败轮省下来的 12 秒又被吃回去了。
		if rest := time.Until(deadline); rest < budget {
			budget = rest
		}
		if budget < time.Second {
			budget = time.Second
		}
		msg, delay, derr := subout.ProbeProxyDelayContext(ctx, apiPort, exitName, probeURL, int(budget/time.Millisecond))
		if ctx.Err() != nil {
			return ctx.Err(), false
		}
		if derr != nil {
			// 0.2.226：控制器/内核连接被关闭（本地会话失效）不是「接口不可用」，
			// 不能回落 mixed-port 再白试一轮 —— 直接作为真实失败向上传。
			if isLocalSessionFailure(derr.Error()) || isAmbiguousLocalFailure(derr.Error()) {
				return derr, false
			}
			// 连不上控制器 / 没有这个 proxy：接口不可用，交给回落路径。
			return derr, true
		}
		if delay > 0 {
			report(fmt.Sprintf(
				"OpenVPN 出口已开始转发（%s，第 %d 次探测，%ds，%dms）",
				label, tries, int(time.Since(started).Seconds()), delay))
			return nil, false
		}
		// 凭据被拒：再问八遍也是同一个答案（0.2.183）。
		//
		// 真机 0.2.182 每轮都有 1–2 行 `openvpn authentication failed: AUTH_FAILED`，
		// 而它出现时我们还在窗口里一轮轮重试。立刻返回，让调用方换下一个候选。
		if openvpnAuthFailed(msg) {
			report(fmt.Sprintf("OpenVPN 出口：%s 拒绝登录（AUTH_FAILED），立刻放弃这个候选", label))
			return fmt.Errorf("出口拒绝登录: %s", tailMsg(msg)), false
		}
		lastMsg = fmt.Sprintf("%s → %s", msg, probeURL)
		if tries%3 == 0 {
			report(fmt.Sprintf("OpenVPN 出口握手中…（%ds，第 %d 次）%s",
				int(time.Since(started).Seconds()), tries, tailMsg(lastMsg)))
		}
		select {
		case <-ctx.Done():
			return ctx.Err(), false
		case <-time.After(nativeOpenVPNWarmupRetryGap):
		}
	}
	if lastMsg == "" {
		lastMsg = "窗口内没有一次探测完成"
	}
	return fmt.Errorf("出口在 %s 内没能开始转发: %s", window, lastMsg), false
}

// tailMsg 截短内核返回的错误，避免一行日志被证书/路径刷满。
func tailMsg(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return "：" + s
}

// warmupNativeViaMixedPort 是老的探测方式：经 mixed-port 发一个明文 HTTP 请求。
//
// 保留它只作为 API 不可用时的兜底。它的致命限制见 warmupNativeOpenVPN 的注释：
// 入站的 5s 上限 + retry(10 次) 会把「握手需要更久」误判成「节点死了」。
func (b *warpBackend) warmupNativeViaMixedPort(
	ctx context.Context, mixedPort int, label string, window time.Duration,
	report func(string),
) error {
	if window <= 0 {
		window = nativeOpenVPNWarmupWindow
	}
	if mixedPort <= 0 {
		return fmt.Errorf("内核 mixed-port 未就绪，无法预热出口")
	}
	proxyURL, err := url.Parse("http://127.0.0.1:" + strconv.Itoa(mixedPort))
	if err != nil {
		return err
	}
	// 请求上限也要压在窗口内（0.2.162）：短窗下给 12s 会直接越过窗口。
	reqTimeout := nativeOpenVPNWarmupReqTimeout
	if window < reqTimeout {
		reqTimeout = window
	}
	cli := &http.Client{
		Timeout: reqTimeout,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			DisableKeepAlives: true,
			// 判的是「字节能来回」，不是「证书可信」：目标固定是 Cloudflare 的
			// anycast IP，出口链路做 TLS 中间人时该由出口策略处理。
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	deadline := time.Now().Add(window)
	started := time.Now()
	attempts := 0
	var lastErr error
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempts++
		target := egressProbeURL(attempts - 1)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		resp, gerr := cli.Do(req)
		if gerr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusNoContent ||
				(resp.StatusCode >= 200 && resp.StatusCode < 500) {
				report(fmt.Sprintf(
					"OpenVPN 出口已开始转发（%s，第 %d 次探测，%ds）",
					label, attempts, int(time.Since(started).Seconds())))
				return nil
			}
			gerr = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		lastErr = gerr
		// 每 3 次报一行：窗口内大约 30 行以内，既能看到在推进，又不会刷屏。
		if attempts%3 == 0 {
			report(fmt.Sprintf("OpenVPN 出口握手中…（%ds，第 %d 次）",
				int(time.Since(started).Seconds()), attempts))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(nativeOpenVPNWarmupRetryGap):
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("窗口内没有任何请求完成")
	}
	return fmt.Errorf("出口在 %s 内没能开始转发: %w", window, lastErr)
}

// warmResult 是一条候选出口的预热结果（0.2.203 从 verifyNativeOpenVPNEgress
// 的局部类型提上来；0.2.230 起不再用于排序，只用于失败说明与记录）。
type warmResult struct {
	idx  int
	name string
	node string
	err  error
	// window 是这条候选**实际拿到的**预热窗（0.2.210）。短窗超时和满窗超时
	// 是完全不同的证据强度，失败记忆必须据此区分。
	window time.Duration
}

// verifyNativeOpenVPNEgress 在连接期把出口真正拉起来，必要时换中继。
//
// 循环结构对齐电脑版 connect.go 的 openvpnMaxAttempts（一个中继在 warmup
// 窗口内没能开始转发，就换下一个；全部失败才判整次连接失败）。
//
// **换中继的方式与电脑版不同，但是等价的**：
//
//	电脑版  opts.openvpnNode = &node; startAndVerify(...)
//	        —— 每个组合重建整份配置 + 重启内核
//	手机端  PUT /proxies/订阅出口 {"name": "openvpn-exit~1"}
//	        —— 换的是配置里**已经渲染好**的备选出口
//
// 必须这样做的原因见 subout 里 egressAltSuffix 的注释：mihomo 重载配置时
// 不关闭旧 proxy 实例（tunnel.UpdateProxies 只是整体替换 map），而原生
// openvpn 出站的 runCtx 不挂在配置生命周期上 —— 重载一次就泄漏一条永远在
// 跑的旧隧道 + 两组 ticker。手机端一次会话可能要换好几个中继，泄漏会累积。
//
// 而备选出口是**惰性**的（不拨号就不握手、不起 goroutine），所以预渲染
// 2 个备选的代价接近零，却能做到「不重建配置就换中继」。
func (b *warpBackend) verifyNativeOpenVPNEgress(
	ctx context.Context, apiPort, mixedPort int, cands *nativeEgressCandidates,
	ow *openvpnWatch, fw *frontWatch, report func(string),
) error {
	if cands == nil || len(cands.NodeIDs) == 0 {
		return fmt.Errorf("没有可用的 OpenVPN 节点")
	}
	// 本轮预热的记账追踪从这里开始（0.2.213）：只有本轮写进去的才允许被抖动轮撤销。
	b.beginWarmupRound()
	// **前置会话已经断了，就别再花一个窗口去预热中继**（0.2.215）。
	//
	// 真机 2026-12-17 08:0x（0.2.214 那份日志）第二次失败轮 55.2s：
	//
	//	[front] 内核自报前置重握手（第 1 次）：… Handshake did not complete after 5 seconds
	//	[front] 内核自报前置重握手（第 2 次）…
	//	[tunnel] 前置 10s 内没能确认可过数据，仍然尝试拉起 OpenVPN 出口（可能超时）
	//	[front] 内核自报前置重握手（第 3 次）…
	//	[engine] 连接失败: 前置交接后数据面不通：第 1 次探测超时，内核已自报前置重握手 3 次
	//
	// 中继是跑在前置**里面**的：前置的 wireguard 会话握不上，中继再健康也不可能转发。
	// 那一轮等于拿 20s×3 个候选去反复确认同一件已知的事。判据用日志自己的口径：
	// 3 次 = 会话已断（探测那边早就在用这个数，见 probeWarpBaseDataPlane 的早判）。
	if fw != nil {
		if n := fw.rawFlapsNow(); frontSessionDead(n) {
			report(fmt.Sprintf(
				"前置会话已断（内核自报重握手 %d 次 ≥ %d）：本轮不再预热中继，"+
					"直接换端点/换节点", n, frontFlapsDead))
			return fmt.Errorf("%w：前置会话已断（内核自报重握手 %d 次）", errWarpBaseNoDataPlane, n)
		}
	}
	// **并行预热**（0.2.137）。
	//
	// 真机 2026-12-11 07:5x：三个候选串行预热，前两个各 32s 超时、第三个 4s 成功
	// —— 用户等了 75.7s。而这里的探测是按**出口名**打 /proxies/{name}/delay，
	// 每个候选是独立实例，天然可以并行；谁先成功就用谁。
	//
	// 串行唯一的理由是「换中继要切出口组」，但那一步在**选完赢家之后**做一次就够。
	results := make(chan warmResult, len(cands.NodeIDs))
	// 0.2.239：候选握手总预算 13s、并发 5 路滑动窗口（连接困难审计建议）。
	// 8 秒会误杀 8–12s 才握上手的节点；16 路齐发会自造拥塞/丢包、更易触发
	// AUTH_FAILED（同源并发登录）。整个预热（含 mixed-port 复核）共用这一个 deadline。
	budget := nativeCandidateBudget(ctx)
	if budget <= 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("OpenVPN 中继：剩余时间不足以完成出口校验: %w", context.DeadlineExceeded)
	}
	// 0.2.248：预算到点时把这轮的候选局面一起报出来（见 candidateWarmupSummary）。
	sum := &candidateWarmupSummary{}
	budgetError := func() error {
		return candidateWarmupBudgetError(ctx, budget.Round(time.Millisecond), *sum, report)
	}
	wctx, wcancel := context.WithTimeout(ctx, budget)
	defer wcancel()
	type warmTask struct {
		idx      int
		exitName string
		nodeID   string
		window   time.Duration
	}
	tasks := make([]warmTask, 0, len(cands.NodeIDs))
	for i, nodeID := range cands.NodeIDs {
		exitName, ok := cands.AltName(i)
		if !ok {
			continue
		}
		// 窗口按候选给（0.2.162）：刚失败过的只给短窗。
		//
		// 并行预热下「窗口」= 每个候选各自的等待上限，所以这里缩的是**失败轮**
		// 的总时长；而只要有新的/健康的候选，它照旧享受满窗。
		window := nativeWarmupWindowFor(len(cands.NodeIDs))
		if b.openVPNRecentlyFailed(nodeID) {
			window = nativeOpenVPNWarmupWindowDead
		}
		// 单个候选窗口再长也不能越过整轮总预算（0.2.234）。
		if window > budget {
			window = budget
		}
		tasks = append(tasks, warmTask{idx: i, exitName: exitName, nodeID: nodeID, window: window})
	}
	if len(tasks) == 0 {
		return fmt.Errorf("OpenVPN 出口：没有可用的候选出口名")
	}
	spawned := len(tasks)
	sum.candidates = len(tasks)
	// 5 路滑动窗口：有候选失败就补下一个，最多同时 nativeWarmupConcurrency 条。
	next, inflight := 0, 0
	launchMore := func() {
		for inflight < nativeWarmupConcurrency && next < len(tasks) {
			t := tasks[next]
			next++
			inflight++
			// 0.2.251：预算摘要里的「已并行 N 路」记**实际发射数**（滑动窗口上限
			// 5 路时，8 个候选在 0 失败时只起了 5 路）。以前这里直接取 len(tasks)，
			// 导致 0 失败时误报「已并行 8 路」。
			sum.spawned = next
			go func(t warmTask) {
				// 每个候选只报自己的失败，不刷屏：成功/总败由主循环统一说。
				err := b.warmupNativeOpenVPNQuiet(wctx, apiPort, t.exitName, t.nodeID, t.window)
				results <- warmResult{idx: t.idx, name: t.exitName, node: t.nodeID, err: err, window: t.window}
			}(t)
		}
	}
	launchMore()
	// 用户要求「日志打印实际并行数」：这句在预热开始时就说清楚本轮真的
	// 起了几个 goroutine，不必等到首个候选通过才有得看（全灭轮也能看到）。
	report(fmt.Sprintf("OpenVPN 出口：候选预热并行数 %d（并发上限 %d，候选 %d 个，上限 %d）",
		inflight, nativeWarmupConcurrency, len(tasks), 1+nativeEgressAltCount))
	var lastErr error
	// authFail：本轮有多少候选明确 AUTH_FAILED（凭据被拒），用于最终错误摘要（0.2.225）。
	authFail := 0
	// delayBroken：本轮有没有候选的失败是「检测本身出错」而不是「探到了没转发」（0.2.186）。
	delayBroken := false
	remaining := len(tasks)
	// passed：预热通过（数据面尚未确认）的候选，最后只用来写失败说明。
	var passed []warmResult
	// warmStarted：整轮并行预热的开始时刻，首个通过的候选用它算「候选握手」耗时（0.2.230）。
	warmStarted := time.Now()
	// 0.2.233：候选握手也进连接分项账本。首个通过时停表；全灭/取消的轮次
	// 在函数返回时把整段预热（含 mixed-port 复核）记完。
	warmRecorded := false
	defer func() {
		if !warmRecorded {
			connectTimingFrom(ctx).add(connectStageWarm, time.Since(warmStarted))
		}
	}()
	handshakeLogged := false
	// 0.2.226：本地会话失效（旧 socket 已关闭 / 网络不可达）时立刻放手，
	// 不再让每个候选烧满 11s/20s 预热窗 —— 换端点、换中继都救不了一条
	// 已经失效的本地 socket。
	localTicker := time.NewTicker(500 * time.Millisecond)
	defer localTicker.Stop()

collect:
	for {
		// 预算到点优先收手：结果通道里即使已经堆了一批「被取消」的失败，
		// 也不再逐条处理/写失败记忆，直接失败交给上层换下一轮。
		if wctx.Err() != nil {
			return budgetError()
		}
		if remaining <= 0 {
			break collect
		}
		select {
		case <-wctx.Done():
			return budgetError()
		case <-localTicker.C:
			if b.localSessionFailureSeen("") {
				report("OpenVPN 出口：观测到本地会话失效（旧 socket/网络不可达），提前放弃本轮预热")
				return fmt.Errorf("%w：本地会话失效，提前放弃本轮预热", errWarpBaseNoDataPlane)
			}
		case r := <-results:
			if wctx.Err() != nil {
				return budgetError()
			}
			remaining--
			inflight--
			launchMore()
			if r.err != nil {
				lastErr = r.err
				sum.failed = append(sum.failed, fmt.Sprintf("%s: %s", r.node, shortErrStr(r.err)))
				report(fmt.Sprintf("OpenVPN 出口：中继 %s 未能起来（%v）", r.node, r.err))
				if b.localSessionFailureSeen(r.err.Error()) {
					report("OpenVPN 出口：观测到本地会话失效（旧 socket/网络不可达），提前放弃本轮预热")
					return fmt.Errorf("%w：本地会话失效，提前放弃本轮预热（%v）",
						errWarpBaseNoDataPlane, r.err)
				}
				if openvpnDelayBroken(r.err.Error()) {
					// 探测本身报错：这不能算「节点死」的证据，反而正是要复核的理由（0.2.186）。
					delayBroken = true
				}
				// **短窗超时不是「节点不行」的证据**（0.2.210）。
				//
				// 真机 2026-12-16 07:1x：14 次连接只有 3 次成功，而 **35 次失败卡在
				// 8s**（短窗）、17 次卡在 20s、3 次 12s。原因是个自我实现的循环 ——
				// 节点满窗失败一次 → 进失败记忆 → 下次只给 8s → 8s 太短又超时 →
				// **再记一次失败记忆** → 永远只有 8s。同一份日志里「清空失败记忆」
				// 只触发过 2 次，之后立刻被下一轮重新武装。
				//
				// 而那条日志里成功轮的中继是 8–10s 才预热完的（第 3 个候选正好在
				// 「已等待 10s」那一刻通过）—— 也就是说短窗内超时几乎什么都没证明。
				//
				// 所以：只有**拿到过像样窗口**的候选失败，才值得写进失败记忆。
				// 不写之后，短窗超时的节点会在记忆 TTL（10 分钟）到期后重新拿到
				// 满窗 —— 循环断开了。
				//
				// 0.2.225：AUTH_FAILED 是凭据被拒（确定性失败），不是网络失败。
				// 它进独立的 auth 冷却，不写 ovpnFailed，也不参与抖动轮撤销。
				// 0.2.228：并行预热下的 AUTH_FAILED 按瞬态处理（同源并发登录
				// 本身就会触发），只有独占登录的重复拒绝才写冷却。
				if openvpnAuthFailed(r.err.Error()) {
					authFail++
					b.clearOpenVPNFailure(r.node)
					cooled, transient := b.noteOpenVPNAuthFailure(r.node, spawned)
					switch {
					case transient:
						report(fmt.Sprintf(
							"OpenVPN 出口：%s 凭据被拒（AUTH_FAILED），本轮 %d 个候选并行登录，"+
								"按瞬态处理不写冷却", r.node, spawned))
					case cooled:
						report(fmt.Sprintf(
							"OpenVPN 出口：%s 独占登录连续 %d 次凭据被拒，写入 %v 冷却",
							r.node, openvpnAuthStrikeLimit, openvpnAuthCoolTTL))
					}
				} else if b.inLocalRecoveryGrace() {
					// 0.2.227：本地失效复位后的恢复过渡期，网络刚回来，中继大面积
					// 超时多半是过渡态 —— 暂不写节点失败记忆，避免批量判死。
					// 0.2.228：过渡期还包括整段首次恢复尝试（可能超过固定 30s），
					// 文案把两种生效条件都写上，避免日志误导。
					report(fmt.Sprintf(
						"OpenVPN 出口：本地故障恢复过渡期（复位后 %s 内或首次恢复尝试进行中），"+
							"%s 的预热失败暂不记节点失败记忆",
						localRecoveryGrace, r.node))
				} else if !b.nodeFailureAllowed(r.err.Error()) {
					// 0.2.226：本地会话/socket 失效（或孤立 operation not permitted）
					// 不是节点的结论 —— 不写失败记忆、不给它短窗。真正的复位由 Engine
					// 在本次 Connect 返回后统一做（关旧内核/清端点缓存/重建）。
					report(fmt.Sprintf(
						"OpenVPN 出口：%s 失败归因本地会话/网络（%s），不记节点失败记忆",
						r.node, shortErrStr(r.err)))
				} else if openvpnWarmupWorthMarking(r.window) {
					b.markOpenVPNFailed(r.node)
					b.noteWarmupMarked(r.node)
				} else {
					report(fmt.Sprintf(
						"OpenVPN 出口：%s 只在 %s 的短窗里超时（不是满窗），不记失败记忆"+
							"—— 否则它会永远只剩短窗", r.node, r.window))
				}
				continue
			}
			report(fmt.Sprintf("OpenVPN 出口：中继 %s 预热通过（第 %d 个候选先到）", r.node, r.idx+1))
			if !handshakeLogged {
				handshakeLogged = true
				warmElapsed := time.Since(warmStarted)
				warmRecorded = true
				connectTimingFrom(ctx).add(connectStageWarm, warmElapsed)
				report(fmt.Sprintf("[耗时] 候选握手 %dms（首个通过 %s，并行 %d 个候选）",
					warmElapsed.Milliseconds(), r.node, spawned))
			}
			passed = append(passed, r)
			sum.passed = len(passed)
			// 0.2.230：**第一条预热通过的立刻用**，不等其余候选、不做测速排名。
			//
			// 测速排名（rankWarmedRelays，0.2.203）让每个成功轮多花几条候选 × 最多
			// 8s 的预算，用户要的是「先连上」。现在这里只做「出口校验」：
			// 切到这条出口 → 确认数据面真的在转发；通过就是它，没通过再等下一条。
			verifyStart := time.Now()
			verr := b.switchNativeEgressExit(wctx, apiPort, r.name)
			quickTimedOut := false
			if verr == nil {
				// 0.2.240（审计 P1）：连接期不再做 1s 同步快判 —— 两次成功轮都
				// 100% 卡满 1s 后才放行（1005ms / 1002ms），实质是白等。出口校验
				// 改到连接之后的异步任务（markNativeEgressReady 的 trace 复核，
				// warp=on / 国家不符写 egressLeak 熔断），连接立省 1.0s。
				quickTimedOut = true
			}
			verifyElapsed := time.Since(verifyStart)
			connectTimingFrom(ctx).add(connectStageVerify, verifyElapsed)
			// 三段耗时（WARP 试检 / 候选握手 / 出口校验）必须都留在日志里：
			// 用户按这三行验收提速效果。
			elapsed := fmt.Sprintf("[耗时] 出口校验 %dms（%s",
				verifyElapsed.Milliseconds(), r.node)
			if verr == nil && quickTimedOut {
				elapsed += "，出口校验异步（连接后后台复核）"
			}
			report(elapsed + "）")
			if ctx.Err() != nil {
				return ctx.Err() // 整轮耗尽，不是节点失败
			}
			if verr != nil {
				lastErr = verr
				if b.nodeFailureAllowed(verr.Error()) {
					b.markOpenVPNFailed(r.node)
				}
				report(fmt.Sprintf(
					"OpenVPN 出口：中继 %s 预热通过但出口校验没过（%v），继续等其它候选",
					r.node, verr))
				continue
			}
			if quickTimedOut {
				// 0.2.240：连接期不再等出口 trace → **先放行**。后台补校验由下面的
				// markNativeEgressReady 完成：它起的那次 trace 若看到 warp=on /
				// 出口国家不符，会把 subEgressLeak 写进快照，App 的泄漏监控据此
				// 熔断（0.2.135/0.2.138）。
				report(fmt.Sprintf(
					"OpenVPN 出口：%s 的出口校验改为异步（连接不等待；"+
						"后台确认回退到 WARP/直连才熔断）", r.node))
			}
			// **这里绝不能再 DELETE /connections（0.2.152）**：
			// 会把刚验证通过的 openvpn 链路自己掐断，它要重新握手（软重置），
			// 复核恰好落在重置窗口里，一个健康中继被判死。
			wcancel() // 其余候选的预热没必要继续跑
			b.markNativeEgressReady(r.node)
			// 连上了：下一轮不必偏爱 TCP 中继（0.2.189）。
			b.noteOpenVPNSuccess()
			// 测速挪到连接之后、后台只记录（0.2.230）：不等它、不参与选路。
			b.measureRelayedSpeedBackground(mixedPort, r.node, report)
			return nil
		}
	}

	// 0.2.239：总预算到点时不再一律直接放弃 —— 如果本轮有「已握手且没有反复
	// 重握手」的出口证据（delay 接口可能只是测不出，而不是链路不通），再给
	// mixed-port 一个 3 秒复核窗口（审计建议）。没有这类证据就保持原行为。
	if wctx.Err() != nil {
		if ow != nil && ow.everHandshook() && !ow.repeatHandshake() && !delayBroken &&
			mixedPort > 0 {
			if dl, ok := ctx.Deadline(); ok && time.Until(dl) >= nativeMixedPortRecheckWindow+300*time.Millisecond {
				rctx, rcancel := context.WithTimeout(ctx, nativeMixedPortRecheckWindow+200*time.Millisecond)
				ok := b.tryMixedPortRecheck(rctx, apiPort, mixedPort, cands, ow,
					nativeMixedPortRecheckWindow, report)
				rcancel()
				if ok {
					return nil
				}
			}
		}
		// 0.2.241（审计 P1）：预算用尽 = 候选全灭；前置健康时下一次优先 TCP 中继。
		if frontHealthyForTCP(fw) {
			b.noteAllOpenVPNFailed()
		}
		return budgetError()
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("没有尝试任何节点")
	}
	// **并行预热全灭之后，再用 mixed-port 串行验一次**（0.2.174）。
	//
	// 真机 0.2.173 原文，同一轮里两组互相矛盾的事实：
	//
	//	[tunnel] [mihomo] [OpenVPN](openvpn-exit~1) handshake complete: prefixes=[10.211.1.241/32]
	//	[tunnel] [mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 10s idle
	//	[tunnel] OpenVPN 出口：中继 jp-183.76.241.248-1219 未能起来（20s 内… Timeout → http://208.67.222.222/）
	//	[tunnel] OpenVPN 出口：中继 jp-138.64.213.195-56621 未能起来（20s 内… Timeout → https://8.8.8.8/）
	//
	// **OpenVPN 层明明握手成功、在发 keepalive（`sent ping packet`），而三条
	// `/proxies/{name}/delay` 探测全超时。** 也就是说坏的可能不是中继，而是
	// 「delay 这个接口在这条链路上就是测不出来」。
	//
	// 两条路本来就完全不同：delay 让内核**按出口名**拨一次；mixed-port 是走
	// **出口组**的完整用户路径。前者坏了不代表后者坏。全灭时花最多一个候选的
	// 窗口去试后者，比让用户整轮重来便宜得多。
	// **复核前先看有没有「握手过」的证据**（0.2.181）。
	//
	// 0.2.174 引入复核的依据是「OpenVPN 层握手成功、保活一直在发，而三条 /delay
	// 全超时」—— 那是 delay 接口测不出，复核值得花一个窗口。可 0.2.180 真机两轮
	// 都长这样：
	//
	//	[tunnel] [front] 前置小结：心跳 4/4 通（最长连续失败 0 次），内核自报重握手 0 次
	//	[tunnel] OpenVPN 出口：中继 jp-126.47.113.94-1982 未能起来（20s… Timeout）
	//	[tunnel] OpenVPN 出口：中继 jp-175.177.44.198-1836 未能起来（20s… Timeout）
	//	[tunnel] OpenVPN 出口：中继 jp-131.147.41.6-1195 未能起来（20s… Timeout）
	//	[tunnel] 并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
	//	[tunnel] OpenVPN 出口握手中…（17s，第 3 次）
	//	[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发 … 耗时=51.5s
	//
	// 整轮里**一条 `handshake complete` 都没有**：出口压根没握上手，delay 没有
	// 误判，复核只能再等 17 秒然后得出同一个结论。51.5s 里 17s 是这样白烧的。
	//
	// ow == nil 的路径（订阅模式，0.2.181 还没接线）没有观察口 → 保持 0.2.174 旧行为。
	// **反复重握手的出口不算「delay 测不出」**（0.2.214）。
	//
	// 真机 2026-12-17 07:0x 的失败轮：一个窗口里 `handshake complete` 出现 4 次、
	// peer-id 依次 163 / 133 / 165 / 24 —— 这条中继自己挂不住，可 0.2.181 的门
	// 只问「有没有握过手」，于是照样放行，又烧了 17 秒（67.7s 那轮的最后一段）。
	if mixedPortFallbackEligible(ow != nil, ow != nil && ow.everHandshook(), delayBroken,
		ow != nil && ow.repeatHandshake(), mixedPort, len(cands.NodeIDs)) {
		if len(passed) > 0 {
			report(fmt.Sprintf(
				"预热通过 %d 条但数据面确认失败（最后错误：%v）：改用 mixed-port 串行复核一次"+
					"（delay 接口可能测不出这条链路）", len(passed), lastErr))
		} else {
			report("并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）")
		}
		// **复核打在有证据的那条出口上**（0.2.218）。
		//
		// 原来固定打首选。真机 2026-12-17 19:0x 的 81.1s 轮里，证据来自备选：
		//
		//	[OpenVPN](openvpn-exit~1) sent ping packet after 15s idle     ← 还活着的是 exit~1
		//	中继 ru-5.143.102.95-3872 未能起来（20s）… 五条全超时
		//	并行预热全灭：改用 mixed-port 串行复核一次
		//	OpenVPN 出口握手中…（17s，第 3 次）                            ← 却在复核 exit（首选）
		//
		// 证据属于 exit~1、复核却打 exit，那 17 秒注定白烧。
		// 复核也要留在 13 秒总预算里：剩余时间不够就不启动，交给上层换下一轮。
		warmWindow := nativeOpenVPNWarmupWindow
		if dl, ok := wctx.Deadline(); ok {
			if rem := time.Until(dl); rem < warmWindow {
				warmWindow = rem
			}
		}
		if warmWindow <= 0 {
			return budgetError()
		}
		if b.tryMixedPortRecheck(wctx, apiPort, mixedPort, cands, ow, warmWindow, report) {
			return nil
		}
	}
	if wctx.Err() != nil {
		if frontHealthyForTCP(fw) {
			b.noteAllOpenVPNFailed()
		}
		return budgetError()
	}
	// 全灭：记住这一轮，下一次优先试 TCP 传输的中继（0.2.189）。
	//
	// 只在「真的全灭」时才记 —— 单个候选失败不算，否则会白白把 udp 中继挤到后面。
	b.noteAllOpenVPNFailed()
	if ow != nil && ow.repeatHandshake() && !delayBroken && mixedPort > 0 && len(cands.NodeIDs) > 0 {
		report(fmt.Sprintf(
			"并行预热与串行复核都没能确认数据面，且出口在本轮反复重握手（%s 各 ≥2 次 handshake complete）："+
				"它不是「delay 测不出」而是自己挂不住，跳过 mixed-port 复核（省下一个窗口）",
			strings.Join(ow.repeatHandshakeExits(), "、")))
	} else if ow != nil && !ow.everHandshook() && !delayBroken && mixedPort > 0 && len(cands.NodeIDs) > 0 {
		report("并行预热与串行复核都没能确认数据面，且本轮没有任何出口完成过握手、delay 检测也没报错：跳过 mixed-port 复核（0.2.174 的复核只救「链路其实在转发、只是探测测不出」）")
	}
	return withAuthFailedHint(
		fmt.Errorf("试了 %d 个 OpenVPN 中继都没能开始转发（最后一个错误：%w）",
			len(cands.NodeIDs), lastErr), authFail)
}

// tryMixedPortRecheck 用给定预算做一次 mixed-port 串行复核：把出口组切到有证据的
// 那条出口，经完整用户路径预热并确认数据面；成功则标记就绪并返回 true。
// ow 可为 nil（订阅模式旧路径）：此时退回首选出口，与 0.2.174 的行为一致。
func (b *warpBackend) tryMixedPortRecheck(
	ctx context.Context, apiPort, mixedPort int, cands *nativeEgressCandidates,
	ow *openvpnWatch, window time.Duration, report func(string),
) bool {
	if window <= 0 || cands == nil {
		return false
	}
	evidenced, node := "", ""
	if ow != nil {
		evidenced = ow.evidencedExitName()
		node = ow.nodeOfExit(evidenced)
	}
	confirmName, confirmNode := pickConfirmExit(cands, evidenced, node)
	if confirmName == "" {
		return false
	}
	if err := b.switchNativeEgressExit(ctx, apiPort, confirmName); err != nil {
		return false
	}
	if b.warmupNativeViaMixedPort(ctx, mixedPort, confirmNode, window, report) != nil {
		return false
	}
	if derr := b.confirmEgressDataPlane(ctx, mixedPort, confirmNode, report); derr != nil {
		return false
	}
	report(fmt.Sprintf("mixed-port 复核通过：中继 %s 其实在转发（delay 接口误判）", confirmNode))
	b.markNativeEgressReady(confirmNode)
	return true
}

// withAuthFailedHint 在本轮混有 AUTH_FAILED 时，于最终错误串后追加提示，
// 同时保留 %w 错误链（errors.Is 仍然成立）（0.2.225）。
func withAuthFailedHint(err error, n int) error {
	if err == nil || n <= 0 {
		return err
	}
	return fmt.Errorf("%w（含 %d 条 AUTH_FAILED：节点凭据被拒）", err, n)
}

// egressMixedPortConfirmAllowed 决定「并行预热全灭之后要不要再花一个窗口做
// mixed-port 复核」。纯函数，便于用例钉住。
//
// 三条立项理由，任一成立就做：
//
//	knowsEvidence=false（没有观察口，如订阅模式）→ 保持 0.2.174 旧行为
//	sawHandshake=true（本次连接见过握手/保活）   → delay 误判的形状
//	delayBroken=true（delay 接口自己报错）       → **探测本身废了**，不是链路死
//
// 第三条是 0.2.186 新加的，真机原文（0.2.185 第 3 个节点）：
//
//	[tunnel] OpenVPN 出口：中继 jp-133.32.180.119-5642 未能起来
//	         （出口在 8s 内没能开始转发: An error occurred in the delay test → https://1.1.1.1/cdn-cgi/trace）
//	[tunnel] 并行预热全灭，且本轮没有任何出口完成过握手：跳过 mixed-port 复核
//
// 那句 `An error occurred in the delay test` 是 mihomo 的 REST 层在说「这次探测
// 本身没做成」，和 `Timeout`（探到了，没转发）完全是两件事。把它当成「没有握手
// 证据」一起跳掉，等于把 0.2.174 想救的那类情况重新扔掉。
func egressMixedPortConfirmAllowed(knowsEvidence, sawHandshake, delayBroken, repeatHandshake bool) bool {
	if !knowsEvidence {
		return true
	}
	// delay 接口自己报错 = 探测废了，与链路无关，仍值得复核（0.2.186）。
	if delayBroken {
		return true
	}
	// 同一出口反复重握手 = 它自己挂不住，复核只能再得出同一个结论（0.2.214）。
	if repeatHandshake {
		return false
	}
	return sawHandshake
}

// mixedPortFallbackEligible 组合「要不要复核」的四条判据与端口/候选前提（0.2.225）。
//
// 单独抽出来是为了把「全灭后必须还有 mixed-port 复核路径」从源码字符串断言
// 变成可直接跑的行为用例；判据本身仍由 egressMixedPortConfirmAllowed 决定。
func mixedPortFallbackEligible(
	knowsEvidence, sawHandshake, delayBroken, repeatHandshake bool,
	mixedPort, nodeCount int,
) bool {
	if mixedPort <= 0 || nodeCount <= 0 {
		return false
	}
	return egressMixedPortConfirmAllowed(knowsEvidence, sawHandshake, delayBroken, repeatHandshake)
}

// frontFlapsDead 是「内核自报重握手几次就算前置会话已断」（0.2.215）。
//
// 3 次不是拍的：0.2.185 起探测那边就用「第 1 次探测超时 + 内核自报重握手 ≥2 次」
// 提前收工，而真机 0.2.214 那轮一路数到 3 次、每次都是
// `Handshake did not complete after 5 seconds` —— 那是 wireguard 会话本身没建起来，
// 中继跑在它里面，再等也不会转发。
//
// 参数必须用 rawFlapsNow（自愈不回减），否则自愈会把断线信号销账。
const frontFlapsDead = 3

func frontSessionDead(rawFlaps int) bool {
	return rawFlaps >= frontFlapsDead
}

// openvpnDelayBroken 报告这段预热失败是不是「delay 检测本身出错」。
// 纯函数，便于用例钉住。逐字对照真机：`An error occurred in the delay test`。
func openvpnDelayBroken(msg string) bool {
	return strings.Contains(msg, "An error occurred in the delay test")
}

// markNativeEgressReady 记录「原生出口已经真的在转发」，并刷新出口信息。
//
// 与老路径的区别：老路径的 ExitIP 是包泵在隧道内实测出来的（它自己拥有 tun，
// 能用服务器下发的地址发 HTTPS）。原生出口把这一切封装在 mihomo 里，所以唯一的
// 观测口是**经 mixed-port 查一次** —— 那条路径 =
//
//	本地 SOCKS → 出口组 → openvpn 出站 → 前置组 → 订阅节点 → VPN Gate → 目标
//
// 也就是用户流量的同一条路，查到的 IP 就是用户真正的出口。
func (b *warpBackend) markNativeEgressReady(nodeID string) {
	b.mu.Lock()
	b.subEgressKind = "openvpn"
	b.subExitNodeID = nodeID
	// **必须同时清掉上一次会话的出口信息**：这回的出口换了一个中继，
	// 上一轮的 IP / 属地已经无效。不清的话，界面上会先显示一个「上一轮的
	// 国家」好几秒，直到异步查询回来 —— 看起来像「连了日本却显示韩国」。
	// 每次换中继也会再走一遍这里，所以它同时是「换完清空」的那个点。
	b.subEgressIP = ""
	b.subEgressCountry = ""
	b.subEgressLeak = ""
	ports := b.subPorts
	b.mu.Unlock()
	b.clearOpenVPNFailure(nodeID)
	b.clearOpenVPNAuthFailed(nodeID)
	if ports == nil || ports.mixed <= 0 {
		return
	}
	// 异步查：这一刻连接已经可用，不该让出口信息查询（最多几秒）挡住「已连接」。
	// 期望的出口 IP 来自节点 id（"jp-118.240.250.95-1343" → 118.240.250.95）。
	// 用它校验「查回来的出口 IP 到底是不是这个节点」—— 不校验的话，回退到
	// WARP / 直连的会话会顶着节点名字继续跑（真机 2026-12-11：节点是
	// jp-118.240.250.95，出口查回 116.18.91.65 (CN) Chinanet，界面照旧显示
	// 「JP家宽17 · 6.6 MB/s」）。
	// 校验要用整个 id（egressLeakFor 还要取国家代码），不只是 IP；
	// 传进 goroutine 避免闭包外层的 nodeID 在重连时被改指。
	go func(mixed int, nodeID string) {
		// 写入用同一个闭包：两段式（0.2.150）里第一段先把结果落盘，第二段只是补细节。
		apply := func(ip, country, leak, warp string) {
			if ip == "" {
				return
			}
			b.mu.Lock()
			// 端口没变才写：中途断开/重连会把 subPorts 换掉，写进旧会话的出口是错的。
			if b.subPorts != nil && b.subPorts.mixed == mixed {
				b.subEgressIP = ip
				if country != "" {
					b.subEgressCountry = country
				}
				// 回退判据统一走 egressLeakFor（0.2.164）。
				//
				// 旧写法是 `ip != want` 严格比对，0.2.163 真机上把
				// 125.139.176.169（节点）→ 125.139.176.170（出口）判成了回退，
				// 熔断把一条完全正常的家宽链路掐了三次。现在只认「国家不同」，
				// 同一 /24 与同国不同段都放行。
				if leek := egressLeakFor(ip, country, nodeID, warp); leek != "" {
					b.subEgressLeak = leek
				} else {
					b.subEgressLeak = leak
				}
			}
			b.mu.Unlock()
		}
		// 第一段：字面 IP 的 trace（不依赖 DNS，出口刚起来这一刻最可靠），
		// 拿到就立刻显示，界面不必为运营商标注多等几秒。
		if trace, err := b.fetchEgressTrace(context.Background(), mixed, 8*time.Second); err == nil && trace.IP != "" {
			leak := ""
			if trace.Warp == "on" {
				// 出口本该是中继，trace 却说流量从 WARP 出去 —— 中继没在转发，
				// 这条信号比「IP 和节点不一致」更早、更直接（0.2.150）。
				leak = "出口 trace 报 warp=on（流量走了前置 WARP，中继没在转发）"
			}
			apply(trace.IP, trace.Country, leak, trace.Warp)
		}
		// 第二段：尽力补运营商 / 线路类型（家宽还是机房只能由 ip-api 的域名查）。
		// 这一段要 DNS，可能失败 —— 失败就保留第一段的结果，不清空。
		if rich, err := subout.FetchEgressInfo(mixed, 10*time.Second); err == nil && rich.IP != "" {
			apply(rich.IP, rich.Country, "", "")
		}
	}(ports.mixed, nodeID)
}

// nodeIPFromID 从节点 id 里取 IP（id 形如 "jp-118.240.250.95-1343"）。
//
// 取不出来就返回空串 —— 校验会因此跳过，而不是拿一个错的 IP 去比对。
func nodeIPFromID(id string) string {
	// 去掉国家前缀与端口后缀：格式固定为 cc-ip-port。
	i := strings.IndexByte(id, '-')
	if i < 0 || i+1 >= len(id) {
		return ""
	}
	rest := id[i+1:]
	j := strings.LastIndexByte(rest, '-')
	if j <= 0 {
		return ""
	}
	ip := rest[:j]
	if net.ParseIP(ip) == nil {
		return ""
	}
	return ip
}

// warmupNativeOpenVPNQuiet 与 warmupNativeOpenVPN 相同，但不打进度日志。
//
// 并行预热时三个候选会各自报「握手中…（Ns，第 N 次）」，混在一起看不出是谁；
// 主循环只报「谁先到 / 谁失败」，细节留给失败分支的错误信息。
// mixedPort 传 0：并行阶段只能按出口名探测，绝不能用混合端口（那是走组的，
// 会把别的候选的流量算到这个候选头上）。
//
// 0.2.162 起多一个 window 参数：最近失败过的候选只给短窗（见
// nativeOpenVPNWarmupWindowDead），未知/健康的候选给满窗。
func (b *warpBackend) warmupNativeOpenVPNQuiet(
	ctx context.Context, apiPort int, exitName, nodeID string, window time.Duration,
) error {
	// 原生 WARP 已统一验过前置；订阅模式根本没有 warp-base。不要让 16 路
	// 候选各自再测一遍前置，尤其不能在不存在的 warp-base 上等完全部窗口。
	err, _ := b.warmupNativeViaAPI(ctx, apiPort, exitName, nodeID, window, func(string) {})
	return err
}

// confirmEgressDataPlane 在预热通过后再要一次真实数据，确认这条出口真的在转发。
//
// 判据：经 mixed-port 反复取 **Cloudflare trace**（字面 IP，不碰 DNS），
// 直到拿到数据或窗口用尽（0.2.152 改成「等」而不是「一次性判死」）。
//
// 三次演进，每次都是真机日志推着改的：
//
//	0.2.136  一次性 FetchEgressInfo（三个域名源，6s）。域名要 DNS，出口刚起来
//	         时解析本身就可能失败 → 把「通」写成「不通」。
//	0.2.150  先走字面 IP 的 trace（一次成功即可）。
//	0.2.152  改成**窗口内重试**。原因：我们刚刚切了出口组、链路可能正在软重置
//	         （`OpenVPN link closed while reading packet … wait for soft reset`），
//	         一次性探测命中重置窗口就是全军覆没。真机 2026-12-11 20:5x：
//	         同一个中继第一次被判「数据不通」，第二次连接跑出 969 KB/s。
//
// 重试期间**不重连、不切组**：只重发应用层探测，链路自己会完成重置。
// 拿到 trace 的 ip 还能顺带回答一个更要紧的问题 —— `warp=on` 意味着这趟流量是从
// **前置 WARP** 出去的，也就是中继根本没在转发（回退了）。
func (b *warpBackend) confirmEgressDataPlane(
	ctx context.Context, mixedPort int, nodeID string, report func(string),
) error {
	if mixedPort <= 0 {
		return nil // 没有 mixed-port 就没法验，交给后面的出口信息任务
	}
	want := nodeIPFromID(nodeID)
	deadline := time.Now().Add(nativeEgressConfirmWindow)
	var lastErr error
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		trace, terr := subout.FetchTraceViaIPContext(ctx, mixedPort, nativeEgressConfirmTry)
		if terr == nil && trace.IP != "" {
			if trace.Warp == "on" {
				// 数据确实在流动，但出去的是前置 WARP —— 这不是「通」，是回退。
				return fmt.Errorf("trace 报 warp=on（流量走了前置 WARP，中继没在转发）")
			}
			// 回退判据统一在 egress_leak.go（0.2.164）：这里只负责把「同一 /24 的
			// 家宽相邻地址」放过去，别再把正常节点喊成回退。
			if leek := egressLeakFor(trace.IP, trace.Country, nodeID, trace.Warp); leek != "" {
				report(fmt.Sprintf("OpenVPN 出口：数据已通但 %s", leek))
			} else if want != "" && trace.IP != want {
				report(fmt.Sprintf(
					"OpenVPN 出口：出口 IP %s 与节点 %s 不同网段但在同一国家，按正常处理",
					trace.IP, want))
			}
			if attempt > 1 {
				report(fmt.Sprintf("OpenVPN 出口：数据面复核对上了（第 %d 次探测）", attempt))
			}
			return nil
		}
		lastErr = terr
		if !time.Now().Before(deadline) {
			break
		}
		report(fmt.Sprintf("OpenVPN 出口：链路还在重置（第 %d 次探测：%v），继续等",
			attempt, terr))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(nativeEgressConfirmGap):
		}
	}
	// 兜底：字面 IP 的 trace 也可能被中继拦（有的只放行特定端口/域名）。
	// 这一步要 DNS，慢且脆，只在窗口用尽时才走一次。
	info, err := subout.FetchEgressInfo(mixedPort, 8*time.Second)
	if err != nil || info.IP == "" {
		if err == nil {
			err = fmt.Errorf("出口信息为空")
		}
		if lastErr != nil {
			err = fmt.Errorf("trace(IP) %v；%w", lastErr, err)
		}
		return err
	}
	if leek := egressLeakFor(info.IP, info.Country, nodeID, ""); leek != "" {
		// 数据能通，但出口不是这个节点所在国家 —— 属于回退，交给上层熔断处理，
		// 这里只报告（换中继也不解决前置回退）。
		report(fmt.Sprintf("OpenVPN 出口：数据已通但 %s", leek))
	} else if want != "" && info.IP != want {
		report(fmt.Sprintf(
			"OpenVPN 出口：出口 IP %s 与节点 %s 不同网段但在同一国家，按正常处理", info.IP, want))
	}
	return nil
}

// confirmEgressDataPlaneQuick 是 0.2.232 的「1 秒出口校验」：连接期给出口
// 1s 定性（与隧道建立并行，不把整次连接的天花板拉到 2s），给不出结论就先放行。
//
// 与 confirmEgressDataPlane（12s 窗口重试，供 mixed-port 全灭兜底）的区别：
//   - 拿到 trace 且 warp=on 或出口国家不符 → 返回错误：出口回退，熔断这条候选
//   - 拿到 trace 且正常 → nil：放行
//   - 预算内没拿到结论（超时 / 探测出错）→ (nil, true)：先放行连接，后台补校验
//
// 后台补校验复用 markNativeEgressReady 里的异步 trace：它看到 warp=on 或
// 国家不符会写 subEgressLeak，App 的泄漏监控据此熔断（0.2.135/0.2.138）。
// measureRelayedSpeedBackground 在连接成功之后**后台**量一次当前出口的下载吞吐
// （0.2.230）。
//
// 只写一行日志：不参与选路、不改任何状态、不阻塞「已连接」。
// 连接期的「按实测速度挑一条」（rankWarmedRelays）整段删掉了 —— 它让每个成功轮
// 多花几条候选 × 最多 8s 的预算，用户要的是「先连上」。
//
// 用连接期的连接上下文之外的新 context：连上之后原 ctx 可能很快被取消，但这行
// 测速只是记录，与连接是否已经返回无关。
func (b *warpBackend) measureRelayedSpeedBackground(mixedPort int, nodeID string, report func(string)) {
	if mixedPort <= 0 || report == nil {
		return
	}
	go func() {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(mixedPort))
		if a, ok := warp.SocksAddrUsable(addr); ok {
			addr = a
		}
		// 稍等一下：刚确认的数据面和 markNativeEgressReady 的出口信息查询都在用
		// 这条链路，别和它们抢带宽，也等 mihomo 的连接稳定下来。
		time.Sleep(1500 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), nativeRelayRankBudget)
		defer cancel()
		bps, why := warp.MeasureViaLocalSocksTuned(ctx, addr, nativeRelayRankStreams,
			nativeRelayRankWarmup, nativeRelayRankWindow, nativeRelayRankBudget)
		if bps <= 0 {
			report(fmt.Sprintf("[耗时] 后台测速 %s 没拿到数据：%s（只记录，不影响连接）", nodeID, why))
			return
		}
		report(fmt.Sprintf("[耗时] 后台测速 %s ≈%d KB/s（只记录，不参与选路）", nodeID, bps/1024))
	}()
}

// AltName 返回第 i 个候选在配置里对应的出口名（i=0 是首选）。
func (c *nativeEgressCandidates) AltName(i int) (string, bool) {
	if c == nil || i < 0 || i >= len(c.NodeIDs) {
		return "", false
	}
	if i == 0 {
		return subout.OpenVPNEgressName, true
	}
	return subout.NativeEgressAltName(i), true
}

// switchNativeEgressExit 让出口组改用另一个出口实例（换中继）。
//
// 动的是**出口组**（"订阅出口"），成员是 openvpn-exit / openvpn-exit~1 / ~2：
// 每一个都是真的 OpenVPN 出口，只是连的中继不同。这与「切到前置节点」是
// 两回事 —— 0.2.92 最早那一版就是拿 VPN Gate 的节点 ID 去切「订阅节点」组，
// 而那个组的成员是订阅节点名，两者根本不是同一命名空间，切换必然 404。
func (b *warpBackend) switchNativeEgressExit(ctx context.Context, apiPort int, exitName string) error {
	if apiPort <= 0 {
		return fmt.Errorf("内核 API 未就绪")
	}
	if err := subout.SwitchGroupContext(ctx, apiPort, "订阅出口", exitName); err != nil {
		return err
	}
	// **这里是「当前在用哪条出口」的唯一收口点**（0.2.217）。
	// 前置观察器靠它区分「在用那条死了（=这个节点不行）」和「备选闲着超时（=它没被用过）」。
	b.mu.Lock()
	b.activeExitName = exitName
	b.mu.Unlock()
	return nil
}

// activeExit 返回当前出口组指向的出口名（空 = 还没切过，仍是首选）。
func (b *warpBackend) activeExit() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.activeExitName
}

// relayRankSelfCancelled 报告「这次量速失败是引擎自己造成的」而不是中继的问题。
//
// warp 的量速函数在上下文结束时统一报「测速被取消」—— 那可能是调用方给的预算
// 太短（0.2.203 的 bug：预算 2.5s < 800ms 预热 + 2s 采样），也可能是整次连接被
// 取消。两种都不该写进中继的失败记忆：失败记忆会让这个节点在接下来 10 分钟里
// 排到后面、只给短预热窗，等于把一条健康中继判了刑。
func relayRankSelfCancelled(why string) bool {
	return strings.Contains(why, "被取消")
}

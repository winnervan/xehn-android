package engine

// 中继死因观察器（0.2.160）。
//
// 真机五轮日志（2026-12-12 12:0x）确认了这样一件事：WARP 前置、protect、账号、
// 端点探针全都没问题 —— `[protect] 失败 0`、`[front] 前置心跳 3/3 通`，而
// `OpenVPN 出口：中继 kr-xxx 未能起来（出口在 32s 内没能开始转发: Timeout）`
// 照样把两个 KR 中继一起判死。也就是说**坏的是中继本身**。
//
// 但直到这一版，中继的死只有「预热窗口到点」这一种记法：
//
//   - 预热窗口内没转发 → warmupNativeOpenVPNQuiet 返回 error → 主循环 markOpenVPNFailed；
//   - 握手成功、`confirmEgressDataPlane` 数据不通 → **只 report，不记**（这里补上）；
//   - 已经连上的中继**随后自己死掉** → 完全没人管。mihomo 会打一行
//     `[OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m59s`，
//     以前这行只是噪音：它意味着这条出口**已经不再转发**，可下一次连接排序仍然
//     把它排在前面，于是用户又白等 32 秒。
//
// 这里把第三类补上：从内核日志里认出「某条 openvpn 出口已经 ping-restart 超时」，
// 通过出口名（openvpn-exit / openvpn-exit~1 / ~2）反查它对应的 VPN Gate 节点 ID，
// 再交给上层的失败记忆（markOpenVPNFailed，10 分钟 TTL，freshOpenVPNIDs 会跳过）。
//
// **为什么按出口名而不是按节点名**：内核只知道自己在拨哪条出口，不知道 VPN Gate
// 的节点 ID；映射关系只有渲染配置的那一刻知道（nativeEgressCandidates）。

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// openvpnDeadRe 匹配「某条 openvpn 出口已经不再收包」。
//
// 逐字取自真机日志（2026-12-12 12:0x）：
//
//	[tunnel] [mihomo] [OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m13s
//	[tunnel] [mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m59s
//
// 只认 `ping-restart timeout`：`sent ping packet after 20s idle` 是正常保活，
// `handshake complete` 是正常握手，`Closing outdated proxy` 是重载，都不是故障。
var openvpnDeadRe = regexp.MustCompile(`\[OpenVPN\]\((openvpn-exit(?:~\d+)?)\)\s+ping-restart timeout`)

// openvpnExitNameRe 取出任意一行里的出口名（握手 / 保活 / 死亡行都适用，0.2.214）。
var openvpnExitNameRe = regexp.MustCompile(`\[OpenVPN\]\((openvpn-exit(?:~\d+)?)\)`)

// openvpnDeadExitName 报告这一行是否代表「这条出口已经死了」，并取出出口名。
// 纯函数，便于用例钉住。
func openvpnDeadExitName(line string) (string, bool) {
	m := openvpnDeadRe.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// openvpnHandshakeLine 报告这一行是不是「某条出口完成过握手 / 还在保活」的证据。
// 纯函数，便于用例钉住。
//
// 逐字取自真机日志：
//
//	[mihomo] [OpenVPN](openvpn-exit~2) handshake complete: prefixes=[10.211.1.45/32] routes=[] …
//	[mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle
//
// 两句含义不同（一句是刚握上、一句是这条隧道还活着在发保活），但对「delay 接口
// 有没有可能测不出这条链路」这个问题的答案是一样的：隧道确实是活的。
func openvpnHandshakeLine(line string) bool {
	if !strings.Contains(line, "[OpenVPN](") {
		return false
	}
	return strings.Contains(line, "handshake complete") ||
		strings.Contains(line, "sent ping packet after")
}

// everHandshook 报告本次连接里是否见过「出口真的握过手」的证据（0.2.181）。
func (w *openvpnWatch) everHandshook() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.handshakeSeen
}

// anyHandshakeComplete 报告本轮是否至少有一条出口完成过 `handshake complete`
// （0.2.226）。只看握手完成，不看 `sent ping packet` 保活 —— 高延迟归因要求的是
// 「本轮所有中继均无握手完成」。
func (w *openvpnWatch) anyHandshakeComplete() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, n := range w.hsCount {
		if n > 0 {
			return true
		}
	}
	return false
}

// openvpnWatch 把「出口名 → 节点 ID」的映射与内核日志里的死亡行对上。
//
// 零值不可用：用 newOpenVPNWatch 构造。
type openvpnWatch struct {
	report func(string)
	mark   func(nodeID string)

	mu     sync.Mutex
	byName map[string]string // 出口名（openvpn-exit~N）→ VPN Gate 节点 ID
	// dead 只记**真正落下失败记忆**的出口名（同一条只记一次，避免刷屏与重复计数）。
	dead map[string]bool
	// apiPort 是内核 REST 端口，切出口要用它（0.2.165）。0 = 还没就绪。
	apiPort int
	// onDead 在**某条出口第一次被判死**时回调一次，用来把流量切到还活着的备选。
	// 只回调一次（switched）：反复切只会把仅剩的好出口也折腾死。
	onDead   func(deadName string)
	switched bool

	// reported 只记「对不上节点、已经报过一行」的出口名。
	//
	// 必须与 dead 分开（0.2.160 的 CI 用例抓到的 bug）：以前两者共用一个 map，
	// 于是 bind 之前到的那行死亡日志会把名字写进去，等 bind 之后同一条出口再死
	// 就被当成「重复」直接跳过了 —— 失败记忆永远落不下去，映射建立那一刻的
	// 第一次死亡恰好是最该记的那次。
	reported map[string]bool

	// idleReported 只记「已经报过『备选闲着超时』」的出口名（0.2.217）。
	//
	// **必须与 reported 分开**：reported 属于「还没对上节点」那条路径，而同一个出口
	// 完全可能先在 bind 之前死一次（记进 reported）、bind 之后又作为备选闲置超时。
	// 共用一个 map 的话，后者会被前者吃掉，一行都不打 —— CI 的
	// TestOpenVPNWatchMarksOnce 当场抓到了这个（2026-12-17 18:10）。
	idleReported map[string]bool

	// handshakeSeen 记「本次连接里至少有一条出口真的完成过握手」（0.2.181）。
	//
	// 它只服务一件事：并行预热全灭之后要不要再花一个窗口做 mixed-port 复核。
	// 0.2.174 引入那次复核的依据是「OpenVPN 层明明握手成功、`sent ping packet`
	// 一直在发，而三条 /delay 全超时」—— 那是 **delay 接口测不出**，复核值得。
	// 若一条出口连握手都没完成，复核救不了任何东西，只是白烧 17 秒
	// （0.2.180 真机两轮各烧一次，见 verifyNativeOpenVPNEgress 的注释）。
	handshakeSeen bool

	// hsCount 记每条出口在**本轮**里完成过几次握手（0.2.214）。
	//
	// 与 handshakeSeen 的区别是「一次」和「反复」：同一秒里同一个 peer-id 只握一次
	// 是正常建立；而**一个窗口内同一出口握着握着又重握、peer-id 一直换**，说明这条
	// 中继自己挂不住 —— 那不是「delay 接口测不出」，复核救不回来，只会再接 17 秒。
	//
	// 真机 2026-12-17 07:0x（0.2.213 那份日志）失败轮原文，同一轮两分钟内：
	//
	//	[OpenVPN](openvpn-exit~2) handshake complete: … peer-id=163 …
	//	[OpenVPN](openvpn-exit~1) handshake complete: … peer-id=133 …
	//	[OpenVPN](openvpn-exit~2) handshake complete: … peer-id=165 …
	//	[OpenVPN](openvpn-exit~1) handshake complete: … peer-id=24 …
	//	[OpenVPN](openvpn-exit~1) sent ping packet after 11s idle
	//	[tunnel] 并行预热全灭：改用 mixed-port 串行复核一次 …
	//	[tunnel] OpenVPN 出口握手中…（17s，第 3 次）        ← 17 秒，再得出同一个结论
	//	[diag]   连接结束（成功=false） … 耗时=67.7s
	hsCount map[string]int

	// activeName 是**当前真正在用的那条出口**（0.2.217）。
	//
	// 内核把所有渲染进去的出口都拉起来握手、发保活，但出口组只往其中一条送流量。
	// 没被选中的备选**从不承载数据**，于是它自己的 `ping-restart timeout: no packet
	// received for 1m45s` 只是「闲着」，不是「这个节点死了」。
	//
	// 真机 2026-12-17 17:4x（0.2.216）原文，两条备选先后被这么判死：
	//
	//	[出口] 内核自报出口 openvpn-exit~3（节点 kr-59.151.232.87-1195）已停止收包：10m0s 内不再选它
	//	[出口] 内核自报出口 openvpn-exit~2（节点 kr-61.75.19.150-34962）已停止收包：10m0s 内不再选它
	//	[mihomo] [OpenVPN](openvpn-exit~2) ping-restart timeout: no packet received for 1m45s
	//	[mihomo] [OpenVPN](openvpn-exit~2) sent ping packet after 20s idle
	//
	// 结果：两条**从没被用过**的中继进了 10 分钟黑名单，下一轮同国候选从 5 个掉到 2 个
	// （`OpenVPN 出口候选 2 个（首选 kr-183.101.245.95-46513 + 1 个备选中继）`），
	// 其中一条还只拿到 11s 短窗 —— 自己把自己池子掏空了。
	// 0.2.216 把并行宽度提到 5（4 条备选）之后，这个损耗直接翻倍，所以在这里堵住。
	activeName string
	// evidencedExit 是**最近一次给出「这条出口还活着」证据**的出口名（0.2.218）。
	//
	// 只服务一件事：并行预热全灭之后那次 mixed-port 复核该打在**哪条**出口上。
	// 复核原来固定打首选（`cands.AltName(0)`），可真机上给出证据的往往是备选：
	//
	//	[OpenVPN](openvpn-exit~1) sent ping packet after 15s idle     ← 备选还活着
	//	OpenVPN 出口：中继 ru-5.143.102.95-3872 未能起来（20s Timeout）← 首选/备选全超时
	//	并行预热全灭：改用 mixed-port 串行复核一次
	//	OpenVPN 出口握手中…（17s，第 3 次）                            ← 却去复核首选
	//
	// 证据属于 exit~1、复核却打 exit，17 秒必然白烧。
	evidencedExit string
	// activeFn 由引擎注入：直接问「出口组现在指哪条」（0.2.217）。
	// 有它时以它为准 —— 出口切换有 5 个调用点，抄名字容易漏。
	activeFn func() string

	// authFailed 记「凭据被拒」的行数（0.2.188）。只做诊断，不记失败记忆。
	authFailed int
}

func newOpenVPNWatch(report func(string), mark func(nodeID string)) *openvpnWatch {
	if report == nil {
		report = func(string) {}
	}
	if mark == nil {
		mark = func(string) {}
	}
	return &openvpnWatch{
		report:       report,
		mark:         mark,
		byName:       make(map[string]string, 3),
		dead:         make(map[string]bool, 3),
		reported:     make(map[string]bool, 3),
		idleReported: make(map[string]bool, 3),
		hsCount:      make(map[string]int, 3),
	}
}

// repeatHandshake 报告「本轮**当前要复核的**出口有没有反复重握手」（0.2.214）。
//
// 判据：同一条出口在本轮完成过 ≥2 次 `handshake complete`。一条稳定建立、
// 之后只发 keepalive 的隧道永远只有 1 次；握上又掉、掉完再握才会到 2。
//
// 只看「有活着证据的出口（evidencedExit），没有就退回当前在用的出口」：
// 备选出口在后台被内核反复重握手很常见（前置抖时尤其如此），那不是本轮要
// 复核的那条链路自己挂不住，不应该因此跳过 mixed-port 复核。
func (w *openvpnWatch) repeatHandshake() bool {
	return len(w.repeatHandshakeExits()) > 0
}

// repeatHandshakeExits 返回反复重握手的出口名（只用于日志，按名排序保证可复现）。
func (w *openvpnWatch) repeatHandshakeExits() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	name := w.evidencedExit
	if name == "" {
		name = w.activeExitNameOf()
	}
	if name == "" || w.hsCount[name] < 2 {
		return nil
	}
	return []string{name}
}

// setSwitch 装上「出口死了就切走」的能力（0.2.165）。
//
// 必须在内核起来之后调用（那时才有 apiPort），bind 之前或之后都行。
func (w *openvpnWatch) setSwitch(apiPort int, fn func(deadName string)) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.apiPort = apiPort
	w.onDead = fn
}

// pickNextEgress 返回「从 from 切过去」的出口名；没有可切的就返回空串。
//
// 判据只有两条：**不是刚死的这条**、**没被内核判死过**。特意不看「实测速度」——
// 眼下这条已经不再转发，只要能换到一条内核还在收包的，就比原地挂着强。
// 按候选顺序取第一个，保证同一轮里选择是确定的（便于用例钉住）。
func pickNextEgress(cands *nativeEgressCandidates, dead map[string]bool, from string) string {
	if cands == nil {
		return ""
	}
	for i := range cands.NodeIDs {
		name, ok := cands.AltName(i)
		if !ok || name == "" || name == from {
			continue
		}
		if dead != nil && dead[name] {
			continue
		}
		return name
	}
	return ""
}

// bind 记录本次渲染出来的「出口名 → 节点 ID」映射。
//
// 必须在候选渲染之后调用一次（那时才知道 openvpn-exit~1 是哪个节点）；
// 之前收到的日志不会丢，只是无法定位到节点。
func (w *openvpnWatch) bind(cands *nativeEgressCandidates) {
	if w == nil || cands == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, nodeID := range cands.NodeIDs {
		name, ok := cands.AltName(i)
		if !ok || name == "" || nodeID == "" {
			continue
		}
		w.byName[name] = nodeID
		if i == 0 {
			// 首选即当前出口：出口组初始就指向它。
			w.activeName = name
		}
	}
}

// evidencedExitName 返回最近给出「还活着」证据的出口名（0.2.218）。
func (w *openvpnWatch) evidencedExitName() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.evidencedExit
}

// nodeOfExit 返回出口名对应的节点 ID（还没 bind 到就返回空）。
func (w *openvpnWatch) nodeOfExit(name string) string {
	if w == nil || name == "" {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.byName[name]
}

// pickConfirmExit 决定「全灭之后的 mixed-port 复核打在哪条出口上」（0.2.218）。
//
// 纯函数。优先用**有活着证据**的那条（证据属于谁就查谁）；拿不到证据就用首选。
// 返回出口名与节点 ID。
func pickConfirmExit(cands *nativeEgressCandidates, evidenced, evidencedNode string) (string, string) {
	if cands == nil || len(cands.NodeIDs) == 0 {
		return "", ""
	}
	if evidenced != "" && evidencedNode != "" {
		for i := range cands.NodeIDs {
			if name, ok := cands.AltName(i); ok && name == evidenced {
				return evidenced, evidencedNode
			}
		}
	}
	name, _ := cands.AltName(0)
	return name, cands.NodeIDs[0]
}

// setActiveFn 注入「当前出口名」的查询函数（0.2.217）。
func (w *openvpnWatch) setActiveFn(fn func() string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.activeFn = fn
	w.mu.Unlock()
}

// activeExitNameOf 回答「当前在用的是哪条出口」：注入了查询函数就以它为准，
// 否则用 bind 时记下的首选。调用方必须已持锁。
func (w *openvpnWatch) activeExitNameOf() string {
	if w.activeFn != nil {
		if v := w.activeFn(); v != "" {
			return v
		}
	}
	return w.activeName
}

// setActive 记录「出口组现在用哪条出口」（换中继之后调，0.2.217）。
func (w *openvpnWatch) setActive(name string) {
	if w == nil || name == "" {
		return
	}
	w.mu.Lock()
	w.activeName = name
	w.mu.Unlock()
}

// openvpnDeathIsNodeVerdict 报告这次「出口停止收包」算不算这个节点的结论（0.2.217）。
//
// 纯函数。只有**当前在用的那条**死了才说明节点不行；备选闲着超时只是「没流量」。
// activeName 为空（还没 bind，或老路径单出口）时按结论处理 —— 保持旧行为，宁可多记。
func openvpnDeathIsNodeVerdict(deadName, activeName string) bool {
	if deadName == "" {
		return false
	}
	if activeName == "" {
		return true
	}
	return deadName == activeName
}

// observe 看一行内核日志；命中「出口死了」就记一次并把中继标记为失败过。
func (w *openvpnWatch) observe(line string) {
	if w == nil {
		return
	}
	// 凭据被拒只计数、不下结论（0.2.188）。
	//
	// 真机里它长这样（没有出口名，只有组名）：
	//	[mihomo] [TCP] dial 订阅出口 (match Match/) 198.18.0.1:58… --> www.google.com:443
	//	         error: make OpenVPN handshake: openvpn authentication failed: AUTH_FAILED
	// 分不清是哪条出口，所以不能记失败记忆；但「一轮里出现几次」是判断
	// 「同源并发登录」的唯一线索，值得单独计数并在小结里报。
	if openvpnAuthFailed(line) {
		w.mu.Lock()
		w.authFailed++
		n := w.authFailed
		w.mu.Unlock()
		if n <= 3 {
			w.report(fmt.Sprintf("[出口] 第 %d 次凭据被拒（AUTH_FAILED）：这条路线上的候选此刻登录不上", n))
		}
		return
	}
	// 先记「握手过 / 在保活」这个证据（0.2.181），再做死亡判定。
	if openvpnHandshakeLine(line) {
		name := ""
		if m := openvpnExitNameRe.FindStringSubmatch(line); m != nil {
			name = m[1]
		}
		w.mu.Lock()
		w.handshakeSeen = true
		if name != "" {
			w.evidencedExit = name
		}
		// 只数 `handshake complete`：`sent ping packet` 是同一条隧道的保活，
		// 数进去会把「一直很稳」也数成「反复重建」（0.2.214）。
		if name != "" && strings.Contains(line, "handshake complete") {
			if w.hsCount == nil {
				w.hsCount = make(map[string]int, 3)
			}
			w.hsCount[name]++
		}
		w.mu.Unlock()
		return
	}
	name, ok := openvpnDeadExitName(line)
	if !ok {
		return
	}
	w.mu.Lock()
	if w.dead[name] {
		w.mu.Unlock()
		return
	}
	nodeID := w.byName[name]
	if nodeID == "" {
		// 还没 bind（或者这条出口不归我们管）：只报一次，**不写 dead** ——
		// 等映射建立之后同一条出口再死，必须还能落下失败记忆。
		first := !w.reported[name]
		w.reported[name] = true
		w.mu.Unlock()
		if first {
			w.report(fmt.Sprintf("[出口] 内核自报出口 %s 已停止收包（还没对上节点，先不记）", name))
		}
		return
	}
	// **备选闲着超时 ≠ 这个节点不行**（0.2.217）。
	active := w.activeExitNameOf()
	if !openvpnDeathIsNodeVerdict(name, active) {
		first := !w.idleReported[name]
		w.idleReported[name] = true
		w.mu.Unlock()
		if first {
			w.report(fmt.Sprintf(
				"[出口] 备选出口 %s 空闲超时（在用那条是 %s）：它从没被用过，不记失败记忆",
				name, active))
		}
		return
	}
	w.dead[name] = true
	w.mu.Unlock()

	w.report(fmt.Sprintf("[出口] 内核自报出口 %s（节点 %s）已停止收包：%v 内不再选它",
		name, nodeID, openvpnFailTTL))
	w.mark(nodeID)

	// **当前连接要当场切走**（0.2.165）。
	//
	// 0.2.160 只记了失败记忆，下一轮排序不再选它 —— 可是用户此刻正连着，
	// 出口已经不转发，界面却还是「已连接」。0.2.164 真机原文：
	//
	//	[出口] 内核自报出口 openvpn-exit~2（节点 kr-125.131.224.62-1771）已停止收包：10m0s 内不再选它
	//	[mihomo] [OpenVPN](openvpn-exit~2) ping-restart timeout: no packet received for 1m17s
	//	（此后 openvpn-exit~1 还在 "sent ping packet after 20s idle"，活着但没在用）
	//
	// 1 分 17 秒里用户对着一条死链路。这里切成「还活着的备选」。
	w.mu.Lock()
	shouldSwitch := w.onDead != nil && w.apiPort > 0 && !w.switched
	if shouldSwitch {
		w.switched = true
	}
	fn := w.onDead
	w.mu.Unlock()
	if shouldSwitch {
		fn(name)
	}
}

// authFailSummary 返回「本轮凭据被拒次数」的一行（没有则空串）。
//
// 单列出来是因为它和「节点死」是两件事：节点死是探不通，AUTH_FAILED 是
// 对端明确拒绝登录 —— 后者往往意味着同一来源并发登录太多（0.2.179/180/181/182/185
// 每份日志都有 1–3 次）。
func (w *openvpnWatch) authFailSummary() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	n := w.authFailed
	w.mu.Unlock()
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("[出口] 本轮 %d 次凭据被拒（AUTH_FAILED，多为同源并发登录；不计入节点失败记忆）", n)
}

// deadSet 返回这一轮里被内核判死的出口名（切换出口时用来避开它们）。
func (w *openvpnWatch) deadSet() map[string]bool {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.dead) == 0 {
		return nil
	}
	out := make(map[string]bool, len(w.dead))
	for name := range w.dead {
		out[name] = true
	}
	return out
}

// deadNames 返回这一轮里被内核判死的出口名（诊断用）。
func (w *openvpnWatch) deadNames() []string {
	if w == nil {
		return nil
	}
	set := w.deadSet()
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	return out
}

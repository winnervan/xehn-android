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

// openvpnDeadExitName 报告这一行是否代表「这条出口已经死了」，并取出出口名。
// 纯函数，便于用例钉住。
func openvpnDeadExitName(line string) (string, bool) {
	m := openvpnDeadRe.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// openvpnWatch 把「出口名 → 节点 ID」的映射与内核日志里的死亡行对上。
//
// 零值不可用：用 newOpenVPNWatch 构造。
type openvpnWatch struct {
	report func(string)
	mark   func(nodeID string)

	mu     sync.Mutex
	byName map[string]string // 出口名（openvpn-exit~N）→ VPN Gate 节点 ID
	dead   map[string]bool   // 已经记过的出口名（同一条只记一次，避免刷屏）
}

func newOpenVPNWatch(report func(string), mark func(nodeID string)) *openvpnWatch {
	if report == nil {
		report = func(string) {}
	}
	if mark == nil {
		mark = func(string) {}
	}
	return &openvpnWatch{
		report: report,
		mark:   mark,
		byName: make(map[string]string, 3),
		dead:   make(map[string]bool, 3),
	}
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
	}
}

// observe 看一行内核日志；命中「出口死了」就记一次并把中继标记为失败过。
func (w *openvpnWatch) observe(line string) {
	if w == nil {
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
	w.dead[name] = true
	nodeID := w.byName[name]
	w.mu.Unlock()

	if nodeID == "" {
		// 还没 bind（或者这条出口不归我们管）：只报，不记节点。
		w.report(fmt.Sprintf("[出口] 内核自报出口 %s 已停止收包（还没对上节点，不记失败）", name))
		return
	}
	w.report(fmt.Sprintf("[出口] 内核自报出口 %s（节点 %s）已停止收包：%v 内不再选它",
		name, nodeID, openvpnFailTTL))
	w.mark(nodeID)
}

// deadNames 返回这一轮里被内核判死的出口名（诊断用）。
func (w *openvpnWatch) deadNames() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.dead))
	for name := range w.dead {
		out = append(out, name)
	}
	return out
}

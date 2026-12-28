package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

// localRecoveryGrace 是本地会话失效复位后的「恢复过渡期」（0.2.227）。
//
// 断网恢复时物理网络刚回来、WARP 前置/中继还处于半通状态，立刻批量预热会把
// 一批本来能用的节点判超时并写进 10 分钟失败记忆。过渡期内不写节点失败记忆，
// 给中继把窗口留给下一轮。
const localRecoveryGrace = 30 * time.Second

// 本地会话失效标记（0.2.226）。
//
// 系统 O-stop / 底层网络切换 / 旧内核退场之后，内核会打出这些行：
//
//	[WG](warp-base) connection closed: read packet: read udp 192.168.x.x:...->8.6.112.x:2408:
//	                use of closed network connection
//	[WG](warp-base) Failed to send junk packets: write udp ...: write: operation not permitted
//
// 它们不是节点的结论：socket 已被关闭（或本机已没有到达端点的路由）。此时如果
// 把预热超时写进失败记忆，就会白烧节点名额，下一轮还会给健康中继 11s 短窗。
//
// 判据刻意保守：
//   - `use of closed network connection` / `network is unreachable` 单独出现即可判定；
//   - 孤立的 `operation not permitted` 只算「未判定」（可能是系统 VPN 权限问题），
//     不记节点失败、不计账号 streak，但**不**免除 App 的节点名额。
const (
	localClosedNetworkMarker       = "use of closed network connection"
	localNetworkUnreachableMarker  = "network is unreachable"
	localOperationNotPermittedMark = "operation not permitted"
)

// isLocalSessionFailure 报告一条错误文本是否足以判定「本地会话/socket 失效」。
// 纯函数，便于单测钉住。
func isLocalSessionFailure(msg string) bool {
	if msg == "" {
		return false
	}
	return strings.Contains(msg, localClosedNetworkMarker) ||
		strings.Contains(msg, localNetworkUnreachableMarker)
}

// isAmbiguousLocalFailure 报告这条错误只带 `operation not permitted`（不确定是
// 本地会话失效还是系统 VPN 权限问题）。纯函数。
func isAmbiguousLocalFailure(msg string) bool {
	return msg != "" && strings.Contains(msg, localOperationNotPermittedMark)
}

// localSessionFailureVerdict 判断一条错误在「同窗口是否已出现过确凿的本地失败
// 证据」的语境下算不算本地会话失效。
//
// 孤立 operation not permitted → false（归未判定）；但窗口里同时出现过 closed
// network / network is unreachable 时，它就是这个本地故障的后续表现 → true。
func localSessionFailureVerdict(msg string, windowHadConclusive bool) bool {
	if isLocalSessionFailure(msg) {
		return true
	}
	return windowHadConclusive && isAmbiguousLocalFailure(msg)
}

// sessionResetBackend 是 warpBackend 暴露给 Engine 的可选接口（0.2.226）。
// 单测里的假后端也可以实现它，验证 AccountReset / LocalSessionFailure 快照信号。
type sessionResetBackend interface {
	AccountResetCount() int
	LocalFailureEvidence() (conclusive, perm bool)
	ResetAfterLocalSessionFailure()
}

// beginConnectAttempt 在每次 Connect 入口清掉上一轮的本地故障证据与出口实例名。
//
// activeExitName 之前只在 switchNativeEgressExit 写入、从不复位：上一轮最后切到
// ~2，新会话的 openvpnWatch 一上来就会把 ~2 当成「在用那条」，把真正在用的首选
// 当成「闲置备选」而不记失败记忆（0.2.226）。
func (b *warpBackend) beginConnectAttempt() {
	b.mu.Lock()
	b.activeExitName = ""
	// 0.2.228：本地失效复位后的第一次 Connect 就是「首次恢复尝试」，
	// 它整个运行期间都算恢复过渡期（不受 30s 固定窗口限制）。
	if b.recoveryAttemptPending {
		b.recoveryAttemptPending = false
		b.recoveryAttemptActive = true
	}
	b.mu.Unlock()
	b.beginLocalFailureWindow()
}

// beginLocalFailureWindow 清掉「本轮本地失效证据」。任何会拉起 mihomo 内核
// 的连接入口（Connect / StartSubMode）都要先调它，避免上一轮的证据污染本轮的
// 节点失败判据（0.2.226）。
func (b *warpBackend) beginLocalFailureWindow() {
	b.mu.Lock()
	b.localClosedSeen = false
	b.localUnreachableSeen = false
	b.localPermSeen = false
	b.localEvidenceArmed = true
	b.liveLocalFailure = false
	b.liveLocalFailureReported = false
	b.mu.Unlock()
}

// endLocalFailureWindow 停止采集本地失效证据（0.2.227）。
//
// 主动停内核（Stop / Close / 订阅收尾）时，旧出站关闭会打印
// `use of closed network connection`。那不是「本地会话失效」，而是我们自己
// 拆出来的；必须在 Stop 之前先关掉采集，否则 Engine 会把这一轮正常的节点
// 失败误判成“旧会话失效，正在重建”。
func (b *warpBackend) endLocalFailureWindow() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.localEvidenceArmed = false
	b.mu.Unlock()
}

// EndLocalFailureWindow 供 Engine 侧（如 SetSubExit(false)）在主动停内核前调用。
func (b *warpBackend) EndLocalFailureWindow() {
	b.endLocalFailureWindow()
}

// noteLocalFailureLine 记录内核日志里的本地会话失效证据（只在本轮 Connect 内有效）。
func (b *warpBackend) noteLocalFailureLine(line string) {
	if b == nil || line == "" {
		return
	}
	closed := strings.Contains(line, localClosedNetworkMarker)
	unreach := strings.Contains(line, localNetworkUnreachableMarker)
	perm := strings.Contains(line, localOperationNotPermittedMark)
	if !closed && !unreach && !perm {
		return
	}
	b.mu.Lock()
	if !b.localEvidenceArmed {
		b.mu.Unlock()
		return
	}
	if closed {
		b.localClosedSeen = true
	}
	if unreach {
		b.localUnreachableSeen = true
	}
	// 0.2.227：已连接会话里的确凿本地失效单独记一个「live」标记，供健康监护
	// 立即判死；孤立 operation not permitted 不设它（见文件头判据）。
	// 0.2.228：同一次故障会连续打出多行日志，已消费过就不再置位，
	// 避免健康监护在会话切走前把「正在重建」日志重复输出。
	if (closed || unreach) && !b.liveLocalFailureReported {
		b.liveLocalFailure = true
	}
	if perm {
		b.localPermSeen = true
	}
	b.mu.Unlock()
}

// ConsumeLiveLocalFailure 取走「已连接会话出现确凿本地失效」的一次性标记
// （0.2.227）。只返回 true 一次，避免每个 2s tick 重复触发。
func (b *warpBackend) ConsumeLiveLocalFailure() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v := b.liveLocalFailure
	b.liveLocalFailure = false
	if v {
		b.liveLocalFailureReported = true
	}
	return v
}

// ResetLiveLocalFailure 在连接成功进入已连接态前清掉「连接阶段」积累的 live 标记
// （0.2.227）：连接阶段见过 network unreachable 但最终连上了，就不该在第一个
// 2s 采样 tick 立刻被判死。
func (b *warpBackend) ResetLiveLocalFailure() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.liveLocalFailure = false
	b.liveLocalFailureReported = false
	b.mu.Unlock()
}

// LocalFailureEvidence 报告本轮 Connect 是否见过确凿的本地会话失效行，
// 以及是否见过 operation not permitted。供 Engine 和失败记忆判据共用。
func (b *warpBackend) LocalFailureEvidence() (conclusive, perm bool) {
	if b == nil {
		return false, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.localClosedSeen || b.localUnreachableSeen, b.localPermSeen
}

// localFailureBlocksAccount 判断这次失败文本/本轮证据是否属于本地故障
// （账号 streak 不该为它 ++）。
func (b *warpBackend) localFailureBlocksAccount(msg string) bool {
	if isLocalSessionFailure(msg) || isAmbiguousLocalFailure(msg) {
		return true
	}
	conclusive, perm := b.LocalFailureEvidence()
	return conclusive || perm
}

// nodeFailureAllowed 判断连接期的中继失败是否值得写进节点失败记忆。
//
// 三类本地故障文本（含孤立 operation not permitted）一律不算节点证据；
// 本轮内见过 closed network / network unreachable 证据时，连超时文本也一并
// 归因给本地会话 —— 否则会拿节点的名额替本地故障买单（0.2.226）。
func (b *warpBackend) nodeFailureAllowed(errMsg string) bool {
	if isLocalSessionFailure(errMsg) || isAmbiguousLocalFailure(errMsg) {
		return false
	}
	if b.inLocalRecoveryGrace() {
		return false
	}
	conclusive, perm := b.LocalFailureEvidence()
	return !conclusive && !perm
}

// inLocalRecoveryGrace 报告现在是否处于「本地会话失效复位后的恢复过渡期」。
func (b *warpBackend) inLocalRecoveryGrace() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// 0.2.228：首次恢复尝试可能持续 88s+，固定 30s 覆盖不到整次尝试。
	// 只要这次尝试还没结束（Connect 返回时清 active），就一直按过渡期处理。
	if b.recoveryAttemptActive {
		return true
	}
	if b.lastLocalFailureReset.IsZero() {
		return false
	}
	return time.Since(b.lastLocalFailureReset) < localRecoveryGrace
}

// localSessionFailureSeen 报告「错误文本或本轮日志证据里有没有本地会话失效」。
// 孤立 operation not permitted 也算「不要怪到端点/节点头上」，但不算确凿的
// 本地会话失效（App 那边不免名额，见 Engine.Connect 的 localFailure 计算）。
func (b *warpBackend) localSessionFailureSeen(msg string) bool {
	if isLocalSessionFailure(msg) || isAmbiguousLocalFailure(msg) {
		return true
	}
	conclusive, perm := b.LocalFailureEvidence()
	return conclusive || perm
}

// clearEndpointReuseCache 清掉端点复用缓存（上次成功端点 + 已验证端点池）。
//
// 只用于明确的复位路径（账号重置 / 本地会话失效）。节点速度记忆（App 的
// NodeSpeedStore）、订阅缓存、ovpnFailed/ovpnAuthFailed/ovpnSilent 的 TTL 记忆
// 不在这里，也不受影响。
func (b *warpBackend) clearEndpointReuseCache() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.lastGood = map[string]lastEndpoint{}
	b.verified = nil
	b.mu.Unlock()
	if b.workDir != "" {
		_ = os.Remove(b.lastGoodPath())
		_ = os.Remove(b.verifiedPoolPath())
	}
}

// ResetAfterLocalSessionFailure 是 Engine 在判定「本地会话失效」后的复位：
// 清会话级出口名、本轮记账、warp 包级临时状态与端点复用缓存，同时记录日志
// 由调用方负责。真正的内核/会话关闭由调用方紧接着 backend.Close() 完成。
func (b *warpBackend) ResetAfterLocalSessionFailure() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.activeExitName = ""
	b.ovpnMarkedRound = nil
	b.localClosedSeen = false
	b.localUnreachableSeen = false
	b.localPermSeen = false
	b.localEvidenceArmed = false
	b.liveLocalFailure = false
	b.liveLocalFailureReported = false
	b.lastLocalFailureReset = time.Now()
	b.recoveryAttemptPending = true
	b.recoveryAttemptActive = false
	b.mu.Unlock()
	warp.ResetLocalSessionState()
	b.clearEndpointReuseCache()
	// 本地会话失效是「复位」：内核里旧出站/socket 不能留（0.2.226）。
	subout.Stop()
}

// ArmRecoveryAttempt 标记「本地会话失效已发生，下一次 Connect 是首次恢复尝试」
// （0.2.228）。
//
// 已连接会话的健康监护命中本地失效时走这里是唯一入口：App 看门狗随后会断开
// 并重建，这条路径不经过 Connect 失败时的 ResetAfterLocalSessionFailure，
// 不在这里布防的话恢复过渡期（30s 固定窗口 + 首次尝试全程）根本不会生效。
func (b *warpBackend) ArmRecoveryAttempt() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.lastLocalFailureReset = time.Now()
	b.recoveryAttemptPending = true
	b.mu.Unlock()
}

// AccountResetCount 返回本进程内本地 WARP 账号被重置的累计次数（0.2.226）。
func (b *warpBackend) AccountResetCount() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.accountResetCount
}

// resetWARPAccount 真正重置本地 WARP 账号与设备凭据（0.2.226）。
//
// 0.2.225 及之前只删磁盘上的 account.json，却留着内存里的 b.accountJSON；
// 下一次 LoadOrRegisterAccount 看到 accountJSON 非空就直接复用旧凭据，同进程
// 永远不重新注册 —— 这正是「必须重启 App 才能连上」的根因之一。
func (b *warpBackend) resetWARPAccount() bool {
	if b == nil {
		return false
	}
	p := b.accountPath()
	if p == "" {
		return false
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	// 主账号之外，MASQUE / WARP-in-WARP 外层也是 Cloudflare 设备，一并清掉；
	// 文件不存在不算失败。
	for _, name := range []string{"masque.json", "masque-outer.json", "outer.json"} {
		_ = os.Remove(filepath.Join(b.workDir, name))
	}
	// 前置专用账号：内存 + 磁盘。
	warp.ResetFrontAccount(b.workDir)
	b.mu.Lock()
	b.accountJSON = ""
	b.activeExitName = ""
	b.ovpnMarkedRound = nil
	b.accountFailStreak = 0
	b.accountResetCount++
	b.mu.Unlock()
	// 进程级临时状态 + 端点复用缓存。
	warp.ResetLocalSessionState()
	b.clearEndpointReuseCache()
	return true
}

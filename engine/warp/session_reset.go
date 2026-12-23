package warp

import (
	"net/netip"
	"time"
)

// ResetLocalSessionState 清掉「本地会话状态」，用于系统停止/断网/旧 socket 失效后
// 的彻底复位（0.2.226）。
//
// 只清进程级的临时/缓存状态：
//   - 嵌套隧道与 netstack 指针（outer / outerAcct / masqueNest）
//   - MASQUE / 前置账号的进程内副本（masqueAcct；凭据文件由上层决定是否删除）
//   - 上次成功协议 / 快协议失败时刻 / 测速 IP / MASQUE 钉扎失败时刻
//   - 系统 tun 的本地地址（ovpnLocalAddr）
//   - 扫描绑定的网卡与源地址
//
// 不碰用户设置、节点速度记忆、订阅缓存与失败记忆 TTL 这类「用户级/跨会话有效」的
// 状态。也不删除任何凭据文件 —— 那一步由 warpBackend 的账号重置路径负责。
func ResetLocalSessionState() {
	// metaAddr / pingAddr / masqueNest / outer / outerAcct 与 Apply 共用同一份清理。
	ResetTransient()
	masqueAcct = nil
	scanInterface = ""
	scanSourceIP = netip.Addr{}
	lastGoodUnderlay.Store("")
	lastFastProtoFail.Store(time.Time{})
	probeSpeedIP.Store("")
	lastMasquePinFail.Store(time.Time{})
	ovpnLocalAddr.Store("")
}

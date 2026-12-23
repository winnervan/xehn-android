package engine

// exitMetaProxyPort 决定「出口信息查询」该走哪条本地代理端口（0.2.227）。
//
// 背景：分应用 proxy（仅代理所选应用）会把本进程排除出 VPN。此时宿主栈的普通
// socket 走物理网卡直连，fetchExitMeta 拿回来的就是本机公网 IP（真机 UI 显示
// 本地 CN IP，冒充出口）。所以：
//   - 有内核 mixed-port（native WARP+OpenVPN / 订阅）→ 走它，出口信息才是真实出口；
//   - 原生 OpenVPN 却拿不到 mixed-port → 宁可不查（原有保护）；
//   - 其它模式（纯 WARP / Psiphon 等）且本进程 socket 不在隧道内 → 不查，
//     避免把本机 IP 写进出口；
//   - 其余（socket 确实在隧道内）→ 允许直连（proxyPort=0，由系统路由进 tun）。
//
// 返回 ok=false 表示跳过这次查询。纯函数，便于单测钉住。
func exitMetaProxyPort(egress string, hostInTunnel bool, mixedPort int) (port int, ok bool) {
	if mixedPort > 0 {
		return mixedPort, true
	}
	if egress == "openvpn" {
		return 0, false
	}
	if !hostInTunnel {
		return 0, false
	}
	return 0, true
}

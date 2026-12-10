# 0.2.134 · 三个「看起来对、其实错」的地方

真机 2026-12-11 06:2x（0.2.133，OpenVPN 出口 JP）暴露了三处：

## 1. 接口 MTU 还是 1280（0.2.133 生效了一半）

```
[vpn]  系统 VPN 已启用（tun fd=200, MTU=1280）      ← Android 接口
[tunnel] [mihomo] [TUN] … mtu: 1192                ← 内核（我的改动生效了）
```

原因：`tunMtuFor` 里 `forMihomo -> SUB_TUN_MTU` 排在 `s.openvpn ->` **之前**，而
WARP+OpenVPN 走的正是 `forMihomo=true`，那个分支永远命中不到。

改成 `forMihomo -> if (s.openvpn) OPENVPN_TUN_MTU else SUB_TUN_MTU`。
两端现在都是 ≤1192，大包不会再被 1280 的 MSS 切出来。

## 2. 自检量到的是**直连速度**，还报了 verdict=ok

```
[engine] 本进程的 socket 不进隧道（排除自身/分流未覆盖）…
[selfcheck] egress=6753KB/s tunnel=17807KB/s verdict=ok
```

出口/订阅模式下 App 会把自身排除出 VPN，于是 `measureSystemTunnelBps` 里那个
「故意不 protect」的 `net.Dialer` 直接走物理网卡 —— 17.8 MB/s 是家里宽带的速度，
不是隧道的。**假 OK 比不测更危险**：用户会以为链路没问题。

现在先问 `warp.HostStackProbeInTunnel()`，不在隧道内就跳过并说明原因。

## 3. 出口 IP 与本机节点对不上，却没有任何告警

```
[vpn] 出口实测速度 ≈6.6 MB/s（JP家宽17）          ← 6.6 MB/s 对家宽偏高
[engine] 出口 IP 已补全：116.18.91.65 (CN) · Chinanet GD · AS4134 · 家宽
```

节点是 `jp-118.240.250.95`，出口却是中国电信广东 —— 说明这条链路上真正出去的地址
不是那个日本家宽（可能是 WARP 前置，也可能是直连回退）。速度数字也不可信。

现在只要 `exitIp` 不等于节点列表里任何一个 IP，就打：

```
[vpn] 警告：出口 IP … 不在本机节点列表里（尝试的是 JP家宽17）——
      疑似回退到 WARP/直连，这条连接上不要做敏感操作
```

这是**告警不是修复**：回退的根因（为什么 OpenVPN 出口半通/不通，mihomo 仍显示
`handshake complete` 却把数据送去了别处）还没定位，下一步要抓的是
`openvpn-exit` 的数据面计数，而不是继续换节点。

## 验收

- 日志 `系统 VPN 已启用（… MTU=1160）`，mihomo `mtu: 1192`；
- 不应再出现 `tunnel=17807KB/s verdict=ok` 这种直连数字（会变成「跳过：不在隧道内」）；
- 若出口 IP 与节点不符，会看到上面那条警告。

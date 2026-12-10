# 0.2.136 · 「握手成功但什么都打不开」不再算已连接

## 真机（2026-12-11 07:2x，0.2.134，OpenVPN JP）

先确认两件已经修好的事：

```
[vpn] 系统 VPN 已启用（tun fd=161, MTU=1160）        ← 0.2.134 的 MTU 修复生效
[tunnel] [mihomo] [TUN] … mtu: 1192                ← 两端终于一致
[vpn] 这次失败是本机 tun 收尾竞态…用同一节点重试      ← 0.2.132 的竞态重试生效
[engine] 出口 IP 已补全：160.86.192.75 (JP) · Sony Network Communications
                                                    ← 出口 IP == 节点 IP，校验通过
```

然后暴露出真正的「半通」：

```
[tunnel] OpenVPN 出口已开始转发（jp-118.240.250.95-1343，第 1 次探测，4s，417ms）
[diag]   连接结束（成功=true）
[vpn]    测速流中断：failed to connect to speed.cloudflare.com after 5000ms   ×3
[engine] 出口附加信息查询失败：cdn-cgi/trace / ipinfo.io / ip-api 全部 deadline exceeded
[selfcheck] egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
```

**连上了，但一个字节都出不去。** 日志里同时能看到根因的痕迹：

```
[mihomo] [WG](warp-base) peer(…) - Retrying handshake because we stopped hearing back after 15 seconds
[mihomo] [WG](warp-base) awg: transport packet lined up with another msg type
[mihomo] Closing outdated proxy [warp-base] → Device closed
[mihomo] [OpenVPN](openvpn-exit~2) OpenVPN link closed while reading packet:
         read udp [::]:62097: use of closed network connection
```

即：**WARP 前置（warp-base）自己一直在重握手 / 被重载关闭**，而 openvpn 出站的 UDP 是经它出去的
—— 前置一断，openvpn 立刻变成「握手还在、数据全丢」，而且不会自己重拨。

## 改法：预热通过 ≠ 可以开工

`verifyNativeOpenVPNEgress` 在 warmup 成功之后，增加一次**真实数据校验**
（`confirmEgressDataPlane`，6 秒）：

- 经 mixed-port 取一次出口信息，三个源里任一返回即算通；
- 拿不到就判这个中继「握手成功但数据不通」，记一条日志，**继续下一个中继**；
- 绝不把死链报成已连接。

日志会变成：

```
OpenVPN 出口：中继 jp-118.240.250.95-1343 握手成功但数据不通（…），换下一个
```

## 还没做（下一步，按证据顺序）

1. **前置健康**：`warp-base` 反复 `Retrying handshake` 时应当主动换 WARP 端点，
   而不是死等 —— 现在只能在预热窗口里被动看到超时；
2. **awg 参数**：`transport packet lined up with another msg type` 反复出现，
   说明 AmneziaWG 的 junk/i1 参数与这个端点不兼容（丢包），可能才是前置不稳的真因；
3. 换中继时避免重载整份配置（`Closing outdated proxy [warp-base]` 会连带杀掉
   已建立的 openvpn 出站）。

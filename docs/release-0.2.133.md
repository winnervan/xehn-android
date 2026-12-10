# 0.2.133 · 修「大包被丢」：tun MTU 与出口 MTU 对齐（Google Play 连不上）

## 用户报障（2026-12-11）

> 用 xehn 连通后，Google Play 无连接；换 v2rayN 连接后 Google Play 连接正常。

## 根因：本机按 1280 切段，出口只装得下 1192

「WARP 前置 → OpenVPN 家宽节点」是二次封装：

```
系统 tun (1280) → mihomo tun (1280) → OpenVPN 出站 (上限 1192) → WARP (1280)
```

- 引擎的 `nativeOpenVPNMTUFor(1280)` 早就算出 **1192**（1280 − 88 字节封装，整 8）；
- 但两处写 mihomo tun 的 MTU 时都**写死 1280**：`egress_native_warp_openvpn.go` 的
  `MTU: mtu`、`warpbackend.go` 订阅路径的 `MTU: 1280`；
- Android 侧 `VpnService.Builder.setMtu()` 也用 1280（`tunMtuFor` 落在 `else -> s.mtu`）。

于是本机内核按 1280 算 MSS（≈1240），切出的段塞不进 1192 的出口链路。
**PMTUD 被隧道挡住，不回 ICMP**，这些包被静默丢弃 —— 症状就是「小请求正常、大包全丢」：

- Google Play 的 TLS 握手 + 证书链、HTTP/2 大帧 → 连接建立不起来；
- 普通网页分段小，看起来还行（所以之前一直没被当成 MTU 问题）；
- v2rayN 之所以正常：它的 tun MTU 是按自己那条链路配的，不存在这个错配。

## 改法（三处对齐）

| 位置 | 改动 |
|---|---|
| `egress_native_warp_openvpn.go` | mihomo tun MTU 用 `nativeOpenVPNMTUFor(frontMTU)`（1280→1192） |
| `warpbackend.go`（订阅+OpenVPN） | 同上，按 `nativeOpenVPNFrontMTUDefault` 算 1192 |
| `WarpVpnService.tunMtuFor` | 有 OpenVPN 出口时用既有常量 `OPENVPN_TUN_MTU = 1160`（比 1192 更保守，一个包正好一个外层段） |

1160 ≤ 1192 ≤ 1280：任何一层都不会切出装不下的段。

## 怎么验

装 0.2.133 → 连 OpenVPN 出口 → 打开 Google Play：

- 应用列表、详情页、下载都应正常；
- 日志里 `系统 VPN 已启用（tun fd=…, MTU=1160）`，`[mihomo] [TUN] … mtu: 1192`；
- 若仍失败，下一步看 DNS（Play 走 `play.googleapis.com`，要确认没有被 fake-ip 缓存丢掉）。

## 还没做（队列里）

用户认可的另外两件：**MSS 分片黑洞实测**（现在只算不验）、**出口断开熔断**（防流量回退到 WARP IP）。

# 0.2.193 —— 出口测速走 mixed-port（真正那条路），失败必须留下原因

一个主题：接 0.2.192 的收尾。0.2.192 修对了「不要产生 fake-ip」，但**把口子接错了**。

## 真机证据（0.2.192，第一轮）

```
[tunnel] [mihomo] [TCP] 198.18.0.1:34058 --> speed.cloudflare.com:443
[tunnel] [mihomo] [TCP] 198.18.0.1:34028 --> speed.cloudflare.com:443
[tunnel] [mihomo] [TCP] 198.18.0.1:34030 --> speed.cloudflare.com:443
[vpn] 出口实测速度 ≈2.8 MB/s（JP家宽22）
```

`2.8 MB/s` 是好数字，fake-ip 超时也彻底没了 —— 但**源地址是 `198.18.0.1`，也就是 tun**。
那是 Java 那条**兜底**路径。`measureExitBps` 第一步问引擎，引擎返回了 0，于是退回
Java；而引擎一个字的原因都没打，日志上看起来像「0.2.192 没生效」。

## 根因

0.2.192 用的是 `Engine.SocksAddr()` → `warpBackend.SocksAddr()` → `session.SocksAddr()`，
也就是**自研链路**的用户 SOCKS（`本地 SOCKS5 已监听 …（经 WARP + 出口）`）。

但 WARP + 原生 OpenVPN 模式下，**出口是由 mihomo 的 `openvpn-exit` 提供的**：
自研那条链只负责把前置（`warp-base`）交接给内核，它自己没有这个出口。拨过去
一个字节都拿不到，于是老老实实返回 0。

同一份日志里，真正被证明能用的那条路是 **mixed-port**：

```
[tunnel] [mihomo] Mixed(http+socks) proxy listening at: 127.0.0.1:41645
[engine] 出口 IP 已补全：118.0.88.143 (JP) · Open Computer Network · AS4713 …
```

`出口 IP 已补全` 就是经 mixed-port 查回来的（`fetchExitMeta` / `egressProbePort`），
用户自己的流量也走它。出口测速当然应该量这一条。

## 改法

`egressSpeedProxyAddr(mixedPort, socksAddr)`（纯函数）：

1. `mixedPort > 0` → `127.0.0.1:<mixedPort>`，种类记 `mixed-port`；
2. 否则退回 `socksAddr`（会话 SOCKS），种类记 `会话 SOCKS`；
3. 都不行 → 空地址，调用方落「跳过」，不去拨假端口。

`Engine.MeasureEgressViaLocalSocks` 改成用它，并且**四种结局各落一行**：

```
[engine] 出口测速跳过：还没有隧道会话
[engine] 出口测速跳过：mixed-port 与会话 SOCKS 都还没起来
[engine] 出口测速（经 mixed-port 127.0.0.1:41645）没拿到数据：<warp 给的原始原因>
[engine] 出口测速（经 mixed-port 127.0.0.1:41645）≈2.8 MB/s
```

这是 0.2.171 给 `measureSystemTunnelBps` 补 reason 的同一条教训：**「0 且不说话」
在日志里和三件事无法区分**（代理没起来 / 拨号被拒 / 目标不可达），下一轮就只能猜。

`SocksAddrUsable` 从 `warp` 包的私有函数导出（0.2.192 写的），engine 侧复用同一份
地址口径，不重写一遍。

## 硬性闸门

- 引擎返回 0 → 原样退回 Java 多流实现（0.2.192 起保留，一行未删），
  绝不当成「0 KB/s 的节点」去换点。
- `speedLogf` 是 `e.sess` 为 nil 时的安全壳：`(*session).logf` 会在 nil 上取锁，
  测速这种「量不到就算了」的路径不能因为打一行日志把连接弄崩。

## 测试

| 用例 | 位置 | 钉住什么 |
|---|---|---|
| `TestEgressSpeedProxyAddrPrefersMixedPort` | `engine/egress_speed_addr_test.go` | mixed-port 存在时必须优先它，种类要写清楚 |
| `TestEgressSpeedProxyAddrFallsBackToSession` | 同上 | mixed-port 还没起来（0）时退回会话 SOCKS |
| `TestEgressSpeedProxyAddrNone` | 同上 | `127.0.0.1:0` / 无端口 / 非数字端口 → 空地址 |
| `TestEgressSpeedProxyAddrRejectsNegativeMixed` | 同上 | 负值不许拼出 `127.0.0.1:-1` |
| `TestMeasureEgressViaLocalSocksWithoutSession` | `engine/socks_speed_test.go` | 零值 Engine（`sess == nil`）返回 0 且不 panic |

全部登记进 `.github/workflows/ci.yml` 的显式 `-run` 列表。

## 这一版没做

- **`[mihomo] [OpenVPN](openvpn-exit) error reading packet from OpenVPN link: EOF`
  之后整套代理被 `Closing outdated proxy` 关掉**（真机第三轮 RU，刚测出 1.1 MB/s）。
  属「出口掉线后的内核重载与会话语义」，和本版主题不同，留给下一版。
- **探针 1.6s 判「节点无响应（0 次重传）」**：`classifyProbeError` 的口径是有意的
  （0 次重传 = 对面没应声，不是我们没等够），而且那一轮用户 8 秒后就手动停了，
  证据不足以改动，先不动。

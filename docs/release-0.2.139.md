# 0.2.139 · 根因找到了：AmneziaWG 的 h1..h4 写成了 1/2/3/4

## 真机证据（2026-12-11 09:1x，0.2.138）

这轮日志里所有失败都指向同一件事：

```
[vpngate] awg 上游失败：在 30s 内没有找到可用端点（试了 10 次）
[vpngate] 换 wg 再试一次上游… → 15s 5 次全失败
[vpngate] 换 masque…  → sendmsg: operation not permitted
[vpngate] 换 masque-h2… → x509: remote endpoint has a different public key

[tunnel] [WG](warp-base) awg: transport packet lined up with another msg type   ×N
[tunnel] [WG](warp-base) Handshake did not complete after 5 seconds, retrying (try 18)
[tunnel] [warp] 8.6.112.14:2408 上游实测 ≈369 KB/s（低于 390 KB/s 地板），换下一个端点…
[engine] 连接失败: WARP 前置隧道建立失败：在 1m0s 内没有找到可用端点
```

同一个端点上，**引擎自己的 awg 拨号是成功的**（`8.6.112.14:2408 握手成功`），
而 mihomo 的 `warp-base` 永远起不来。差别只有一处配置。

## 根因

`subout/config.go` 渲染 `amnezia-wg-option` 时写的是：

```go
"s1": 0, "s2": 0,
"h1": 1, "h2": 2, "h3": 3, "h4": 4,
```

`h1..h4` 是 AmneziaWG 在**线缆上**使用的消息类型号，必须互不相同、且**不能与
WireGuard 的真实类型重合**（1 = handshake init、2 = response、3 = cookie、
4 = transport data）。写成 1/2/3/4 正是全部重合 —— 于是对端/本端解析时看到
「传输包的类型码与另一种消息类型相同」，也就是日志里那句
`transport packet lined up with another msg type`，握手永远完不成。

引擎侧用的是 `amneziawg-go`，只设 `jc/jmin/jmax/i1`，h 值取库默认（合法且不冲突）
—— 这就是「同端点、引擎能通、mihomo 不通」的原因。

## 改法

```go
"s1": 60, "s2": 60,
"h1": 1234567, "h2": 2345678, "h3": 3456789, "h4": 4567890,
```

- 四个 h 值互不相同、远离 1..4；
- `s1/s2` 不再是 0（0 会让 junk 填充退化）；
- 新增 `engine/subout/awg_option_test.go` 钉住这条（含「不得等于 1..4」「h 值不得重复」），
  已并入 CI 硬门禁。

## 另外两个仍未解的问题（本次不动）

1. **MASQUE(h2) 证书固定失败**：
   `x509: no valid chains built: remote endpoint has a different public key than what we trust in config.json`
   —— 本地 `masque.json` 里 pin 的公钥与端点实际证书不一致，需要重新登记或放宽 pin；
2. **MASQUE(h3) `sendmsg: operation not permitted`**：UDP 发送被系统拒绝，
   说明那条路径的 socket 没有走 protect（或被排除策略拦住）。

这两条只在 awg/wg 全挂时才会被用到；先把 awg 修好，让主路恢复。

## 验收

装 0.2.139 后连 OpenVPN 出口，日志里应当：

- **不再出现** `awg: transport packet lined up with another msg type`；
- `warp-base` 一次握手成功（`Interface state was Down, requested Up, now Up` 之后
  不再有 `Handshake did not complete`）；
- 抓 VPN Gate 时 awg 上游一次就通，不再回退 wg / masque。

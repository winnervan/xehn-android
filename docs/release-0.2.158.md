# 0.2.158 · 前置和自研会话共用一把私钥，被 Cloudflare 来回踢

## 0.2.157 的战果：探针抓到了坏端点

新加的那一步在真机上确实起作用了（用户 2026-12-12 06:2x 日志，第 1 轮）：

```
[tunnel] 前置交接后数据面未通（第 1/3 次）：Timeout
[tunnel] 前置交接后数据面未通（第 2/3 次）：Timeout
[tunnel] 前置交接后数据面未通（第 3/3 次）：Timeout
[tunnel] 前置 8.6.112.126:2408 交接后不转发（第 1/2 次）：换端点重来
[tunnel] [warp] 8.6.112.164:2408 握手成功，验证出口…
[tunnel] 前置交接后数据面已通：162 ms（第 1/3 次）
```

换端点之后立刻通 —— 说明「交接后数据面不通」是**端点相关**的，探针判得准。

## 但同一份日志里还有更关键的信号

凡是「探针通过、出口仍然全超时」的轮次，前置都在做这件事：

```
[WG](warp-base) - Sending keepalive packet
[WG](warp-base) - Retrying handshake because we stopped hearing back after 15 seconds
[WG](warp-base) - Sending handshake initiation
[WG](warp-base) - Received handshake response
[WG](warp-base) - Sending keepalive packet
… 每 15 秒一遍，持续 30–40 秒 …
OpenVPN 出口：中继 jp-61.23.152.58-1643 未能起来（出口在 32s 内没能开始转发: Timeout）
OpenVPN 出口：中继 jp-122.222.94.18-1500 未能起来（… Timeout）
OpenVPN 出口：中继 jp-110.1.221.88-1912 未能起来（… Timeout）
```

也就是说：**能握手成功、keepalive 却拿不到任何回应**。一个 UDP 会话如果只是丢包，
不可能每次都在 15 秒整整齐齐地「听不到回音」；这是典型的「对端把我们的公钥当成另一条
会话」。

这正是本仓库 `connectNativeOpenVPNWARPMode` 注释里早就写过、但我一直没连起来的那句话：

> 预先关闭 netstack 的 baseSess，确保 Cloudflare **同一把私钥绝不同时存在两条会话互踢**

问题在于：本地 `Close()` 只是关掉我们的 socket，**服务端那条会话不会立刻消失**
（wireguard 的 `RejectAfterTime` 是 180 秒）。而我们紧接着交给内核的 wireguard 出站用的
是**同一把私钥**。于是同一把公钥在两处出现 —— 服务端在旧会话和新会话之间来回踢：

- keepalive 发出去被吞（旧会话的接收窗口）；
- 每 15 秒重握手，握手响应倒是能回来（响应走的是新会话）；
- 数据流却落进黑洞，正在拨号的 openvpn 出站全部作废。

这也解释了为什么它是**概率性**的：冷启动（服务端没有旧会话）那一轮 10 秒就通，
有旧会话的那一轮三个中继一起超时 —— 和用户日志里「有时 8–10 秒连上、有时 37–48 秒
全失败」完全吻合。

## 改法：给内核前端换一台设备（独立私钥）

`engine/warp/front_account.go`：

- `EnsureFrontAccount(ctx, workDir, report)`：加载或注册**第二台 WARP 设备**，凭据落
  `front.json`；幂等，只注册一次。
- `FrontAccountReady()`：只用于日志/诊断；没有专用账号时**连接照常**（回落主账号，
  行为等于 0.2.157，只是会偶发抖动）。
- `ResetFrontAccount(workDir)`：连文件一起删。主账号被判定失效时（连续两次连接失败）
  一起重置 —— 真失效的往往是「这台设备被 Cloudflare 判死」，只换主账号等于白换一半。

`BuildWARPBaseParams` 现在优先用前置专用账号渲染内核 wireguard 出站，**地址也跟着账号走**
（拿主账号的 IPv4 配前置私钥，端点会直接丢弃不属于该设备的源地址，比不换更糟）。

在 `warpBackend.PrepareAccounts` 里注册（和主账号同一时机：**建系统 VPN 之前**，
直连、不走隧道）。只对 awg/wg 生效 —— masque/wwarp 走 SOCKS 桥，不存在这个问题。

## 用例（进 CI 硬门禁，`./warp`）

`TestBuildWARPBaseParamsPrefersFrontAccount`：

- 有前置账号时，`PrivateKey/PeerPublicKey` 必须换成前置的，`Address4` 必须跟着换；
- 前置账号缺 IPv6 时沿用主账号 v6（钉住行为，避免以后「一律清空」丢掉 v6 能力）；
- **半份账号**（缺 `PeerPublicKey`）不算就绪，必须回落主账号 —— 否则握手必失败；
- 回落时 awg 的 `jc` 仍要在，否则混淆参数丢失、握手同样必失败。

## 下一份日志要看什么

连接前应该出现：

```
[acct] 已注册前置专用账号（内核前端的 wireguard 用它，避免同一把私钥两条会话互踢）
```

（首次注册一次，之后每次是「前置专用账号已就绪」。）

连接期应该**不再**看到每 15 秒一串
`Retrying handshake because we stopped hearing back after 15 seconds`
—— 偶尔一次是正常的（真丢包），连续两三轮同一条中继全超时才算没修好。

## 还没做

- 前置端点「偶发抖动」若换账号后仍然存在，说明还有第二个成因（任播握手/数据落到不同
  边缘），下一步试「MTU 1280 → 1240」和 `jc/jmin/jmax` 的保守组合。
- 出口的 `ping-restart timeout: no packet received for 1m47s` 仍会出现在**没被选中的**
  备选中继上，属于噪音，但要确认它不会把已选中的那条一起带走。

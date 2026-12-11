# 0.2.154 · 前置每 15 秒重握手：keepalive 25 秒永远赶不上那个阈值

## 0.2.153 的战果

真机（2026-12-11 22:0x，0.2.153）一次日志里连了三次，**全部成功**，没有一次
`系统 tun 已失效`：

```
[diag] 连接结束（成功=true）耗时=13.0s   ← 出口 138.64.97.146 (JP) ASAHI，537 KB/s
[diag] 连接结束（成功=true）耗时=21.8s
[diag] 连接结束（成功=true）耗时=11.5s   ← 696 KB/s
```

而且新加的「保留系统 VPN（原生出口换中继不需要重建 tun）」出现了两次，
说明失败重试那条路现在真的能继续走。

## 现在最大的噪音：前置在抖

同一份日志里，`[mihomo] [WG](warp-base) peer(…)` 反复出现：

```
Retrying handshake because we stopped hearing back after 15 seconds
Sending handshake initiation → Special junks sent → Received handshake response
```

每隔 ~15 秒一次，连接期、空闲期、连上之后都有。而它一重握：

```
[OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m32s
[vpn] 测速流中断：failed to connect to speed.cloudflare.com/198.19.0.8 … after 5000ms
[selfcheck] … tunnel=n/a verdict=tunnel_unreachable
```

## 根因：keepalive 间隔大于重握手阈值

`renderWARPBase` 里写的是 `persistent-keepalive: 25`（Cloudflare 客户端文档里的
常见值）。但 mihomo 的 wireguard 实现有另一条规则：**连续 15 秒没收到对端任何字节
就重新握手**。

空闲期（连接/预热阶段没有用户流量）唯一能「让对端听见我们」的就是 keepalive。
25 秒 > 15 秒 → 每 15 秒必然重握一次；重握期间前置是断的，正在拨号的 openvpn
出站全部作废。这正好解释了「同一批日本节点，有的轮次 32s 全部 Timeout，
有的轮次 500–700 KB/s」。

**改法**：`persistent-keepalive` 25 → 10（`warpBaseKeepalive` 常量）。
代价可以忽略：keepalive 只在没有其它流量时发，32 字节/10 秒。

## 顺带：把「连上后又重配一次」的调用点抓出来

日志里还有一个每次都出现、但来源不明的动作 —— 连上之后 2–4 秒：

```
[engine] 出口 IP 已补全：138.64.97.146 (JP) · ASAHI …
[mihomo] Closing outdated proxy [warp-base]      ← 整个 WG 设备关闭重建
[mihomo] Closing outdated proxy [openvpn-exit~2] / [~1] / [openvpn-exit]
[vpn] 测速流中断：Read timed out                  ← 隧道被换掉，测速直接失败
```

`Closing outdated proxy` 只有一个来源：`subout.Start()` 在**内核已在运行**时
又调了一次 `hub.ApplyConfig`，整份配置被替换。可代码里没有任何「连上之后热升级
配置」的显式逻辑，所以这次把调用点打进日志：

```
[内核] 已在运行，本次 Start 会整份替换配置（已建立的出口链路会被关闭）：warpbackend.go:2841
```

（`runtime.Caller` 带文件名:行号，只在替换时出现，正常连接不刷屏。）

## 用例

`TestWarpBaseKeepaliveBelowHandshakeRetry`：钉住「keepalive < 15」这个**约束关系**
（而不是数字本身），并确认渲染结果与常量一致 —— 以后有人按 Cloudflare 文档改回
25 时会先看到理由。已进 CI 硬门禁。

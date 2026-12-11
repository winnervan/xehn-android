# 0.2.153 · 换中继时把 tun 关了却不重建 —— 后面每个候选都拿着死号

## 0.2.152 的战果

真机（2026-12-11 21:2x，0.2.152）第一次尝试 **20.8 s 就连上了**（上一版 44.3 s），
而且新加的窗口重试正好救了那个候选：

```
OpenVPN 出口：中继 jp-138.64.86.41-28010 预热通过（第 3 个候选先到）
OpenVPN 出口：链路还在重置（第 1 次探测：Get "https://1.1.1.1/cdn-cgi/trace":
              context deadline exceeded …），继续等
OpenVPN 出口：数据面复核对上了（第 2 次探测）
[diag] 连接结束（成功=true）耗时=20.8s
[engine] 出口 IP 已补全：138.64.86.41 (JP) · ASAHI · AS4685 · 共享代理
```

也就是说 0.2.151 的「第一次探测判死健康中继」确实被这一步挡住了。

## 新问题：断开重连后，第 2、3 个候选全部 `bad file descriptor`

同一次日志，用户断开再连，第一个候选真的连不上（三个中继 32 s 全部 Timeout），
然后：

```
[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发 …
[vpn] 这个节点没连上，换下一个…
[session] error -> connecting
[diag] 连接结束（成功=false） fd=217 goroutines=123 耗时=2.5s
[engine] 连接失败: 系统 tun 已失效（bad file descriptor）
```

一次 2.5 s、一次 3.2 s、一次 12.6 s，三个候选有两个直接死在这里。

## 根因：那行 `closeTun(sync = true)` 是自研包泵时代的遗留

```kotlin
EngineBridge.note("[vpn] 这个节点没连上，换下一个…")
if (它没连上) {
    closeTun(sync = true)   // “再让下一次的 TunProvider 用新地址重新建”
    continue
}
```

这句话在**自研包泵**时代成立：tun 是 TunProvider 在 OpenVPN 握手后按服务端下发的
`ifconfig` 地址建的，换节点必须关掉重建。但 WARP 模式 + OpenVPN 从 0.2.92 起走
**mihomo 原生出口**，`installTunProvider(this, null)` —— 这一支根本没有人会再建 tun。

于是：`closeTun` 关掉了唯一那张 tun，`tunFd` 变成 -1，而引擎里的 `setTunFD(138)`
还是那个号。下一次尝试走 `dupTunFD(138)` → `EBADF` → 整次失败。
**每个后续候选都必然死**，这跟节点好坏无关。

顺带解释了 0.2.152 里那条 retry 分支的连环 EBADF：它也是 `closeTun(sync=true)`
之后直接重试，同样没有重建。

## 改法

1. `connectLoop` 开头的 `mihomoOwnsTun`（本轮 tun 是不是我们交给 mihomo 的那张）：
   - **是**（原生出口）：失败后**保留** tun —— 它只是「把 App 的包喂给 mihomo」的
     入口，地址固定 198.18.0.1/30，换中继不需要换它。日志改成
     `[vpn] 保留系统 VPN（原生出口换中继不需要重建 tun）`。
     万一别处已经把它关掉（`haveTun == false`），先 `reestablishMihomoTun()` 补建再用。
   - **否**（自研包泵）：保持原来的 `closeTun(sync = true)`（旧接口占地址会导致
     下一次 establish `Cannot set address`）。
2. 「tun 收尾竞态」那条一次重试分支：关掉之后**必须重建**再重试
   （新增 `reestablishMihomoTun()`：establish → `setTunFD` → 刷新快照）。

## 这一版**没有**动的（下一刀）

日志里第 2 轮「三个中继全部 32 s Timeout」期间，前置 WARP 一直在抖：

```
[WG](warp-base) peer(…) - Retrying handshake because we stopped hearing back after 15 seconds
[OpenVPN](openvpn-exit~2) ping-restart timeout: no packet received for 1m8s
```

前置不稳时，出口的拨号包出不去，三个中继就会「同时 Timeout」。要做的是
前置健康监测 + 主动换 awg 端点（现在是等超时/换会话），以及连上之后那次
`Closing outdated proxy [warp-base]`（前置换实例会把已建立的出口链路一起废掉）。

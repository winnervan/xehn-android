# 0.2.137 · 三个候选并行预热：连接等待 75s → 约 35s

## 真机（2026-12-11 07:5x，0.2.136，成功的一次）

先说结论：**这次通了，而且是干净的通**。

```
[vpn]    本次第 1/3 个：JP家宽16（218.41.216.13:1195）
[tunnel] 中继 jp-218.41.216.13-1195 未能起来（出口在 32s 内没能开始转发: Timeout）
[tunnel] 换中继 jp-126.207.212.64-1522 再试（2/3） → 同样 32s Timeout
[tunnel] 换中继 jp-126.36.95.203-1573 再试（3/3） → 4s / 515ms 开始转发
[engine] 出口 IP 已补全：126.36.95.203 (JP) · SOFTBANK Corp · AS17676 · **家宽**
[vpn]    出口实测速度 ≈2.2 MB/s
[selfcheck] egress=2258KB/s tunnel=2486KB/s verdict=ok
[diag]   连接结束（成功=true）耗时=75.7s
```

出口 IP == 节点 IP（126.36.95.203），熔断没误触发；0.2.136 的数据面校验也执行了
（连接成立前 ipinfo / cloudflare / ip-api 三条都真的走了出口）。

## 但 75.7 秒太久了

串行预热的代价：前两个候选各吃满 32s 窗口，第三个 4s 就通 —— 用户白等 64 秒。

而这些探测打的是 `/proxies/{出口名}/delay`，**每个候选是独立实例**，天然可以并行。

## 改法

`verifyNativeOpenVPNEgress` 改成：

1. 三个候选**同时**预热（`warmupNativeOpenVPNQuiet`，不打进度噪声）；
2. 谁先通过就把出口组切到它（`switchNativeEgressExit` + `CloseAllConnections`）；
3. 再要一次真实数据（0.2.136 的 `confirmEgressDataPlane`）；
4. 成功即取消其余候选（`wcancel`）。
5. 数据不通就继续等其它候选 —— 不再是「按顺序一个个试」。

日志变成：

```
OpenVPN 出口：中继 jp-126.36.95.203-1573 预热通过（第 3 个候选先到）
OpenVPN 出口：中继 jp-218.41.216.13-1195 未能起来（…）
```

最坏等待 ≈ 单次窗口（约 32–35s），而不是 3×32s。

## 还没做

`awg: transport packet lined up with another msg type` 仍反复出现（AmneziaWG 的
junk/i1 参数与端点冲突），以及 `warp-base` 反复 `Retrying handshake` —— 这两件仍是
「前两个候选为什么超时」的怀疑对象，下一步按这个顺序查。

# 0.2.189 发布说明

> 一句话：**TCP 传输的中继从来没被试过。** Kotlin 的 `udpFirst` 把 udp 节点排在 24 个
> 候选最前，引擎只取前 3 个；等这三个 udp 中继全灭时，TCP 那批连门票都没有。
> 现在「全灭之后」给 TCP 一次机会，连上即撤销。

---

## 1. 为什么这一刀是对的路

0.2.185/0.2.186 真机里反复出现同一种形状：**三个 udp 中继全灭、零握手**，而同一时刻
同一 WARP 前置的 **TCP/HTTPS 一路都通**：

```text
[vpngate] 经 WARP 抓取 VPN Gate…                        ← TCP 经前置：成功
[tunnel] [warp] 8.6.112.123:2408 上游实测 ≈1329 KB/s，达标  ← HTTPS 经前置：成功
[tunnel] OpenVPN 出口：中继 jp-160.86.192.75-1195 未能起来（20s… Timeout）
[tunnel] OpenVPN 出口：中继 jp-92.202.74.220-1195 未能起来（20s… Timeout）
[tunnel] OpenVPN 出口：中继 jp-118.240.250.95-1343 未能起来（20s… Timeout）
```

`udpFirst` 本身没错（tcp 传输是 TCP-over-TCP，实测吞吐只有几十分之一），
错的是**没有出口**：全灭了就只能等下一轮，而下一轮拿到的还是同一批 udp。

## 2. 这一版改什么

`warpbackend.go`：

```go
tcpFallbackAt int64                       // 上一轮全灭的时间
const tcpFallbackTTL = 10 * time.Minute   // 只活 10 分钟
noteAllOpenVPNFailed() / noteOpenVPNSuccess() / tcpFallbackWanted()
```

`egress_native_openvpn_connect.go`：

- `buildNativeOpenVPNEgress` 改成**先把能用的候选全部解析出来**（以前拿满 3 个就 break，
  所以 tcp 永远进不了名额），再按需排序；
- `orderCandidatesByProto(list, wantTCP)`：`wantTCP` 时把 tcp 全体提前、各自保持原相对顺序；
- 全灭分支挂 `noteAllOpenVPNFailed()`，预热成功挂 `noteOpenVPNSuccess()`。

预期：一次 `三中继全灭` 之后，下一次点击先试 tcp 中继；只要连上就恢复正常偏好。

## 3. 硬门禁

| 用例 | 守什么 |
|---|---|
| `TestOrderCandidatesByProto` | 不要求时原样；要求时 tcp 提前且保序；全 udp / 全 tcp / 单元素 / 空池不 panic |
| `TestTCPFallbackFlagTTL` | 新后端不偏爱；全灭后偏爱；成功后撤销 |

## 4. 下一份日志要看

1. 全灭轮之后，下一轮出现 `OpenVPN 出口：中继 … 预热通过`，且那个中继的 `proto` 是 tcp
   （日志里 `出口 MTU：… （TCP 中继用内核默认 1500…）` 这行会点明）；
2. 连上之后不再偏向 tcp（吞吐回到 udp 中继的正常水平）；
3. 单个候选失败**不该**触发这条兜底（只有全灭才记）。

## 5. 最后一版（0.2.190）

APK 瘦身 + 家宽白名单持久化 + 必读定稿。之后不再按版推进，只有具体问题才开新版。

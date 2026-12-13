# 0.2.164 发布说明

> 一句话：**出口回退的判据从「IP 必须一模一样」改成「国家必须一样」。**
> 0.2.163 把一条正常的 KR 家宽链路误判成回退，熔断掐了三遍，用户完全上不了网。

## 1. 这一版修的是「连上都用不了」

0.2.163 真机原文（同一轮里反复三次）：

```text
中继 kr-125.139.176.169-995 预热通过（第 3 个候选先到）
数据已通但出口 IP 125.139.176.170 与节点 125.139.176.169 不一致（疑似回退）
出口 IP 已补全：125.139.176.170 (KR) · Korea Telecom · AS4766 Korea Telecom · 家宽
出口校验失败，已断熔：出口 IP 125.139.176.170 与节点 125.139.176.169 不一致
出口回退：为避免暴露真实出口，已断开连接；关闭系统 VPN（失败不留残留）
```

**只差最后一位**，而且查回来明明白白是 `KR · Korea Telecom · 家宽`。

VPN Gate 的家宽节点本来就是这样：OpenVPN server 地址和它真正出网的地时常在
同一段里相邻（运营商 NAT / 多出口 / 拨号池）。旧判据 `ip != want` 把这种正常形态
当成了回退，于是：

1. 连上 → 12~23 秒后熔断断开 → 自动重连 → 又熔断，死循环；
2. 同时暴露了第二处问题：同一条回退触发了**两次**收尾，
   `[engine] Disconnect: session: 状态 stopping 不能转到 stopping`、
   `状态收敛失败: session: 状态 idle 不能转到 idle`。

## 2. 判据改成什么样（`engine/egress_leak.go`）

只有能证明「出去的地址不属于这个节点所在的国家」时才判回退：

| 条件 | 结论 | 说明 |
|---|---|---|
| 出口 IP = 节点 IP | 正常 | — |
| **同一 /24** | 正常 | **本版主修**：家宽相邻地址 |
| 双方国家代码都非空且不同 | **回退** | 最硬的证据 |
| 出口国家 = 节点国家 | 正常 | 同国不同段：NAT / 多出口 |
| 拿不到国家信息 / 格式不认识 | 正常 | 无证据不误判 |

第 5 条的方向是刻意选的：**误断熔 = 用户完全不能用；漏报 = 少一句提示。**

判据抽成纯函数 `egressLeakFor(exitIP, exitCountry, nodeID)`，三处调用点统一走它：

- `confirmEgressDataPlane` 的 trace 分支（带 `loc`）
- `confirmEgressDataPlane` 的兜底分支（带 `EgressInfo.Country`）
- `markNativeEgressReady` 里真正写 `subEgressLeak` 的那一处

0.2.134 的原始动机（节点头 `jp-118.240.250.95`、出口 `116.18.91.65 (CN)`）**仍然抓得住** —— 走「国家不同」那一档。

## 3. 顺带修：熔断重复触发

`WarpVpnService.kt` 加一个只置不清的闩锁 `egressFused`（`AtomicBoolean`）：

- 连上时同步查 `egressLeak` 一处；
- 持续监控收状态流一处；
- 两处都改成 `compareAndSet(false, true)` 才收尾；
- `startLeakWatch()` 在**新会话**开始时复位。

这样同一次回退只会收尾一次，状态机那两句「不能转到」不会再出现；
而下一轮真回退照旧能断（闩锁已复位）。

## 4. 新增硬门禁用例（已同步 `ci.yml`）

`engine/egress_leak_test.go`

| 用例 | 守什么 |
|---|---|
| `TestEgressLeakSlash24IsNotLeak` | 真机那一例逐字复刻：同 /24 不许判回退 |
| `TestEgressLeakSameCountryOtherSubnet` | 同国家不同网段、大小写不同，都不许判回退 |
| `TestEgressLeakStillCatchesRealRollback` | 真回退（JP 节点从 CN 出去）必须抓住，原因要带两边 |
| `TestEgressLeakNoEvidenceMeansNoVerdict` | 任何一边信息不全一律放行（含「国家给了全名」） |
| `TestEgressLeakIPv6IsNotSlash24` | /24 判据只对 IPv4；跨 /24 必须为 false |
| `TestNodeCountryFromID` | `cc-ip-port` 解析；取不出一律空串不猜 |

CI 的 `go test -run` 是显式模式，已把
`TestEgressLeak|TestNodeCountryFromID` 加进 `engine` job。

## 5. 没动的东西

- 预热满窗 20s / 失败短窗 8s（0.2.162）。
- 交接探测第 1 次超时早判（0.2.163）。
- `freshOpenVPNIDs` 的「垫后 + 不删候选 + 不清记忆」。
- `trace 报 warp=on` 这条回退判据（它比 IP 比对更早、更直接，原样保留）。
- MTU 链、三出口预渲染、换出口只 `PUT /proxies/订阅出口`。

## 6. 验证方式

真机连一次，盯这几行：

```text
中继 kr-125.139.176.169-995 预热通过（第 3 个候选先到）
出口 IP 已补全：125.139.176.170 (KR) · Korea Telecom · 家宽
```

**不应该**再出现：

```text
出口校验失败，已断熔
出口回退（…）：已断开连接
```

判定：

1. 同一 /24 的家宽节点能稳定连上并保持（不再 12~23 秒被掐）；
2. 若真出现回退（出口国家 ≠ 节点国家），只应看到**一次**
   `出口校验失败，已断熔`，且不再跟着两句「状态不能转到」。

# 0.2.163 发布说明

> 一句话：**前置交接探测不再把剩下的 5 秒送给一条已经断掉的会话。**
> 第 1 次超时就问一句「内核自己说了什么」，说断了就立刻换端点。

## 1. 上一版（0.2.162）真机结果：达标

0.2.162 的失败轮提速在真机上完全兑现：

| 轮次 | 0.2.160 | 0.2.162 实测 |
|---|---|---|
| 2 中继全失败 | 38.4s | **15.6s** |
| 3 中继全失败 | 31.6s | 未出现（第 3 轮转成功） |

日志原文（0.2.162 第 2 轮）：

```text
[tunnel] 全部 2 个候选都在 10m0s 内失败过：不丢候选，按旧顺序试但预热窗口缩到 8s
[tunnel] OpenVPN 出口：中继 kr-175.214.80.206-40862 未能起来（出口在 8s 内没能开始转发: Timeout → https://1.1.1.1/cdn-cgi/trace）
[tunnel] OpenVPN 出口：中继 kr-125.141.9.212-50366 未能起来（出口在 8s 内没能开始转发: Timeout → https://1.1.1.1/cdn-cgi/trace）
[diag] 连接结束（成功=false） 耗时=15.6s
```

三条判据全中：短窗生效、候选没被删、失败轮 15.6s（目标 ≤27s）。

## 2. 这一版改什么：前置交接空转

第 3 轮留下的原文顺序，暴露了一段纯白等：

```text
[tunnel] [warp] 8.6.112.238:2408 握手成功，验证出口…
[tunnel] [warp] 8.6.112.238:2408 上游实测 ≈1127 KB/s，达标
[tunnel] [front] 前置心跳 1：651 ms（内核自报重握手 1 次）      ← 内核已经说会话断过
[tunnel] 前置交接后数据面未通（第 1/3 次）：Timeout
[tunnel] [mihomo] [WG](warp-base) peer(…) - Sending handshake initiation  ← 正在重握手
[tunnel] 前置交接后数据面未通（第 2/3 次）：Timeout
[tunnel] 前置交接后数据面未通（第 3/3 次）：Timeout
[tunnel] 前置 8.6.112.238:2408 交接后不转发（第 1/2 次）：换端点重来
```

内核**已经**自报重握手（而且日志里正在 `Sending handshake initiation`），
后面两次探测（2.5s × 2 = 5s）一个字的新信息都没产生。历史上这类会话自愈要
~30 秒，远超过探测窗口。

### 改法：第 1 次超时后先问一句

`probeWarpBaseDataPlane` 现在在第 1 次 Timeout 之后立刻取两个判据：

| 判据 | 结论 | 理由 |
|---|---|---|
| 内核已自报重握手（`flaps > 0`） | **立刻判死，换端点** | 会话确实断了，等下去不会自愈 |
| 内核没自报，但主动心跳也挂 | **立刻判死，换端点** | 整条链路在抖，继续探测没有信息量 |
| 内核没自报，心跳还通 | **继续等第 2、3 次** | 内核出站可能只是还没接管，这种情况是可能自己好的 |

判据抽成了纯函数 `frontProbeVerdictOf(flaps, heartbeatOK)`，因为
`probeWarpBaseDataPlane` 本身要吃一个真实 `apiPort`，单测里跑不了 ——
而这段判据恰好就是用户能感知到的那 5 秒。

顺带给 `frontWatch` 加了两个方法：

- `flapsNow()`：读内核自报重握手次数（nil 安全，返回 0 = 不判死）；
- `probeNow(apiPort)`：按需打一次心跳，结果照样进 `note()`，
  和小结里的 `心跳 x/y` 共用一套计数。

**收益**：那条坏会话的代价从 7.5s（3 次探测）+ 换端点，降到 2.5s（1 次探测）+ 换端点，
省 5 秒；而「可能自愈」的情况行为完全不变。

## 3. 新增硬门禁用例（已同步 `ci.yml`）

`engine/egress_front_verdict_test.go`

| 用例 | 守什么 |
|---|---|
| `TestFrontProbeEarlyVerdict` | 四档组合的判据；`flaps` 档必须优先于心跳档（原因更具体） |
| `TestFrontProbeEarlyVerdictOnlyAppliesToFirstTry` | 判据只在第 1 次之后；省下的时间必须 ≥2s；早判后最坏耗时仍小于预热窗口 |
| `TestFrontWatchFlapsNow` | nil 安全；正常维护行（keepalive / Received handshake response）不许算成 flap；真机那句必须算 |

CI 的 `go test -run` 是显式模式，已把
`TestFrontProbeEarlyVerdict|TestFrontWatchFlapsNow` 加进 `engine` job。

## 4. 没动的东西

- 预热满窗 20s / 失败短窗 8s（0.2.162）。
- `freshOpenVPNIDs` 的「垫后 + 不删候选 + 不清记忆」。
- MTU 链、三出口预渲染、换出口只 `PUT /proxies/订阅出口`。
- `[出口]` / `[selfcheck]` 的免限流白名单。

## 5. 验证方式

真机跑一轮，盯这几行：

```text
前置交接后数据面未通（第 1/3 次）：Timeout
前置 8.6.112.238:2408 交接后不转发（第 1/2 次）    ← 应紧跟在第 1 次之后，不再有 2/3、3/3
```

判定：

1. 坏会话的「第 2/3 次、第 3/3 次」应消失，那一段从 ~7.5s 降到 ~2.5s；
2. 若出现 `前置心跳仍通、内核未重握手：内核出站可能还在接管，继续等剩余探测`，
   说明走的是「可能自愈」那条，行为应和以前一致并且之后真的连上了。

# 0.2.221 — 换前置端点 = 换会话，心跳账必须一起清零

## 真机日志（0.2.220，2026-12-18）的成绩：**10 轮 6 成 4 败**

| 轮 | 结果 | 耗时 | 关键指标 |
|---|---|---|---|
| 1 | **失败** | 123.3s | 旧端点 6/6 通、新端点 4/4 通，仍被旧 `maxMs=908` 判「前置一直在抖」 |
| 2 | 成功 | 80.6s | 换端点后心跳 1/2 通，中继全灭走 WARP-only 兜底 |
| 3 | 成功 | 34.4s | 4/4 通、中继全灭走兜底 |
| 4 | **失败** | 50.8s | 心跳 4/4 通，3 条中继全灭（不属本版） |
| 5 | **失败** | 3.9s | bad fd 竞态（不属本版） |
| 6 | 成功 | 24.1s | `egress_limited` 后重测，`forward_slow` |
| 7 | 成功 | 18.9s | `egress_limited` |
| 8 | 成功 | 33.2s | `forward_slow` |
| 9 | **失败** | 28.6s | 5 条中继 20s Timeout，正常全灭（不属本版） |
| 10 | 成功 | 26.7s | `forward_slow` |

全部 10 轮：`tunnel_unreachable` 0、`HTTP 429` 0、`隧道测速失败原因` 0。
0.2.220 的「后台心跳控制器不可达不计心跳成败」验收通过：失败轮 1 里新端点
全部 `前沿交接后数据面已通`、三条中继的失败原因都是「出口在 20s 内没能开始转发:
Timeout」，**没有**一处旧端口 `connection refused` 被记成心跳失败。

## 失败轮 1（第 96–276 行，123.3s）的时序

1. 旧端点 `8.6.112.124:2408`：心跳 1–6 = `179/908/166/202/207/177 ms` 全通，
   内核自报重握手 0 次（第 164 行小结：`心跳 6/6 通（最长连续失败 0 次）`）；
2. 第 165 行：中继全灭，但「前置一直在抖（最大心跳 908 ms ≥ 500 ms）」，
   走「换端点重来而不是换节点」；
3. 第 176 行换到 `8.6.112.252:2408` 并提示「重握手计数清零，新会话自己重新记账」；
4. 新会话心跳 7–10 = `166/174/172/177 ms` 全通（第 270 行小结累计 `10/10 通`），
   上游实测 `≈6237 KB/s`、出口 `104.28.254.63 (CN)`、本地 SOCKS5 已通；
5. 但第 272 行 `laggy()` 仍拿**旧端点的 908 ms** 判「前置一直在抖」，
   第 273 行又撤销 3 条中继失败记忆，第 275 行整轮以 `成功=false` 结束。

根因：`noteEndpoint` 只清了 `flaps / unresolved / floodFired` 三项，没清
`maxMs / lastMs / ok / fail / streak / worst / rounds / healedFlaps / idleReported /
portFail / portOK`。换端点后新会话继承了旧端点的最高延迟，`laggy()` 判据
`okCount>0 && maxMs>=frontLaggyMs` 在新端点上继续成立 —— 与 214 行注释
「换端点 = 换会话，账必须清零」不一致，也与 0.2.180 的日志文案
「新会话自己重新记账」不一致。

## 改法（一件事：换端点时把整本会话账清零）

`engine/front_watch.go` 新增 `resetSessionLocked()`（调用方持 `w.mu`），
`noteEndpoint` 换端点分支付改为调用它：

- 清统计：`flaps / ok / fail / streak / worst / rounds / lastMs / maxMs /
  healedFlaps / idleReported / portOK / portFail / unresolved / floodFired`；
- 不动配置：`report / onFlood / apiPort / endpoint`；
- 同端点（`ep == w.endpoint`）仍直接返回、不许清零；
- 换端点日志改为 `[front] 换了前置端点（A → B）：心跳与重握手计数清零，新会话自己重新记账`。

不动 `frontLaggyVerdict` / `laggy()` 判据（`TestFrontLaggyVerdict` 固定判据表不变），
不动 WARP-only 兜底分支。

## 用例（CI 149 → 150 PASS）

`TestFrontWatchEndpointResetsSession`（已登记进 `.github/workflows/ci.yml` engine 包 `-run`）：

1. 端点 A 打一笔完整账：908ms 成功、1 次 `Timeout` 失败、1 次控制器没问到、
   1 次重握手后自愈 → `laggy()==true`、`maxLatencyMs()==908`、小结含自愈与没问到；
2. 换端点 B → `laggy()==false`、`maxLatencyMs()==0`、`flapsNow()==0`、`summary()==""`，
   日志含 `换了前置端点`；
3. 新会话 `note(170)` → 不抖、`maxLatencyMs()==170`、小结为 `心跳 1/1 通`，
   不带旧的自愈 / 没问到 / 连续失败；
4. 同端点再次 `noteEndpoint` → 不清零（908ms 仍抖）；
5. nil receiver 安全。

## 下版判据（下一份日志对着看）

1. 换端点后新会话的小结只反映新端点：若旧端点有 908ms、新端点全 166–177ms，
   应看到两个独立小结，且新端点之后 **不再** 触发「前置一直在抖…换端点重来」；
2. 新端点在 `10/10 通` 且 `maxMs < 500` 时，`laggy()` 必须为 false —— 不应再
   出现同一轮里换两次端点、或换端点后立刻再撤销中继失败记忆；
3. 同端点（没有换）内出现 ≥ 500ms 心跳时，仍要照旧判抖并换端点重来；
4. 失败轮 1 第 4 点里「三条中继 20s Timeout 全灭」本身不是本版范围：换端点后
   仍可能全灭走 WARP-only 兜底，但**不应**在 `10/10 通` 后再来一次换端点。

## 同批没动（留作独立一刀）

- 中继判据与串行复核 / 出口失败文案一致性（轮 1 复核能转发却最终说「试了 3 个…
  没能开始转发」）；
- `forward_slow` 本机转发段老账；
- 旧内核 keepalive `operation not permitted` / goroutine 泄漏；
- `AUTH_FAILED` 仅诊断、MASQUE 兜底、UDP 全灭 → TCP 兜底真机验证；
- 出口测速 `HTTP 429` 换源；
- APK 94MB 瘦身；
- 失败轮 5 的 tun bad fd 轮间竞态（`WarpVpnService.kt` / `egress_native_warp_openvpn.go:695-705`
  / `warpbackend.go:2978`；非 WARP 兜底类，与单点修复分开）；
- 失败轮 2/4/9 的中继全灭与 20s Timeout（属中继判据/出口预热老账，本版不动）。

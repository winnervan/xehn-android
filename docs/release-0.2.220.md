# 0.2.220 — 换内核时旧心跳敲错门，别记成「前置不通」

## 这份日志（0.2.219，2026-12-18 真机）的成绩：**4 成 1 败**

| 轮 | 结果 | 耗时 | 关键指标 |
|---|---|---|---|
| 1 | 成功 | 33.7s | `egress=201KB/s tunnel=228KB/s verdict=egress_limited` |
| 2 | 成功 | 21.6s | `egress=740KB/s tunnel=461KB/s verdict=forward_slow` |
| 3 | 成功 | 33.2s | `egress=291KB/s tunnel=84KB/s verdict=forward_slow` |
| 4 | **失败** | 60.3s | KR 轮，第 899 行 `连接结束（成功=false）` |
| 5 | 成功 | 49.4s | `egress=479KB/s tunnel=216KB/s verdict=forward_slow` |

0.2.219 的「测速被取消」修复验收通过：全日志没有 `tunnel_unreachable`，没有
「测速被取消 → 重测」之外的误判。

## 失败轮（第 820–900 行）的时序

节点 `KR家宽62`，3 条 OpenVPN 中继全部 `出口在 20s 内没能开始转发: Timeout`。
心跳 816ms（≥ 500ms）触发「前置抖动轮」 → 换端点 `8.6.112.70:2408 → 8.6.112.75:2408`，
重握手计数清零，新内核起在 **36883**；旧内核「Server closed」。

随后出现这一行（**第 845 行**）：

```text
[front] 前置心跳 5 失败：控制器请求失败: Get "http://127.0.0.1:35673/proxies/warp-base/delay?…":
        dial tcp 127.0.0.1:35673: connect: connection refused（连续 1 次，内核自报重握手 0 次）
```

35673 是**上一个**内核的端口。老心跳 goroutine 带着旧端口进入新内核切换窗口，
`port != apiPort` 的检查在 `setAPIPort(36883)` 执行前还没成立，于是探测了死端口。
`note()` 把它记成第 5 次心跳失败，于是最终小结（第 897 行）：

```text
[front] 前置小结：心跳 4/5 通（最长连续失败 1 次），内核自报重握手 1 次
```

旧端点的 4 次成功 + 新端点的 1 次「没问到」混成一轮，读的人会以为前置真的有 1 次不通。
这和 0.2.176 被 0.2.177 修掉的病是同一个：`probeNow` 里已经有
`frontControllerDown → notePortDown` 的分流，**后台心跳这支漏了**。

## 改法（一件事：后台心跳也先问 frontControllerDown）

新增 `frontWatch.noteHeartbeat(msg, ms, err)`：命中 `frontControllerDown` 时走
`notePortDown`（只加 `portFail`，**不计入 ok/fail/streak/worst**），否则照旧 `note`。
`startHeartbeat` 改调它，`probeNow` 行为不变。

## 用例（CI 147 → 149 PASS）

- `TestFrontControllerDownHeartbeatNotCounted`：真机第 845 行原句只进 `portFail`，
  `Timeout` 仍记失败，小结 `心跳 1/2 通 … 1 次没问到`；
- `TestFrontControllerDownHeartbeatIsWired`：结构性合同，`startHeartbeat` 必须调
  `noteHeartbeat`，不许退回直接 `note()`。

## 下版判据（下一份日志对着看）

1. 换端点重建内核时，若再出现旧端口 `connection refused`，应写成
   `前置心跳未取到（第 N 次）：… 不计入心跳成败（0.2.177）`，小结是
   `心跳 x/x 通 … 另有 N 次没问到（控制器不可达，不计）`，**不能**再出现
   `前置心跳 5 失败：控制器请求失败`；
2. 真 `Timeout` 仍记为失败，`前置心跳 N 失败：Timeout` 不许消失；
3. 失败轮第 900 行的早判走的是 `flaps > 0 → frontProbeDeadFlaps`
   （「不再等剩余 2 次」），**不在本版范围内** —— 那一轮 892 行已经有
   `Handshake did not complete after 5 seconds`，还没等来新的应答。
   下一刀候选：992–900 的早判窗口 / 新端点交接后的重握手判定。

## 同批没动

- 出口测速 `HTTP 429` 缺换源（0.2.219 note 里的待办）；
- `forward_slow` 本机转发段老账；
- `noteEndpoint` 只清 flaps/unresolved/floodFired，不清心跳账（换端点后 laggy
  判据可能继承旧 `maxMs`）—— 与 214 行注释有口径差，但改它会让
  `undoWarmupRoundMarks` 的触发条件变化，留作独立一刀。

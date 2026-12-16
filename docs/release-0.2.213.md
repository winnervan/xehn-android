# 0.2.213 — 判定说「不是节点的结论」，记账却留着

## 这份日志（0.2.212，2026-12-16 22:5x）的现场

四轮：RU 25.2s ✅ / JP 41.6s ✅ / US **87.8s ✗** / US 21.5s ✗。
0.2.212 的候选轮换确实生效了（候选 3→8、`全部 N 个候选都在…失败过` 只出现 1 次、
8s 死仍是 0 次），但 US 轮把另一处矛盾照了出来 —— **同一轮里两句话互斥**：

```text
[tunnel] 中继 us-73.16.124.95-1960 未能起来（出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）
[tunnel] [front] 前置心跳 2：850 ms
[tunnel] 中继 us-69.203.217.107-1489 未能起来（出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）
[tunnel] 并行预热全灭，且本轮没有任何出口完成过握手…：跳过 mixed-port 复核
[tunnel] 中继全灭但前置一直在抖（最大心跳 850 ms ≥ 500 ms）：这轮不是节点的结论，换端点重来而不是换节点
[tunnel] 前置 8.6.112.69:2408 本轮不成立（第 1/2 次）：换端点重来
…
[tunnel] 中继 us-73.16.124.95-1960 未能起来（出口在 11s 内没能开始转发: Timeout）  ← 只剩短窗
[tunnel] 中继 us-69.203.217.107-1489 未能起来（出口在 11s 内没能开始转发: Timeout）
[tunnel] 中继全灭但前置一直在抖（最大心跳 850 ms ≥ 500 ms）：这轮不是节点的结论…
[diag]   连接结束（成功=false） … 耗时=87.8s
```

判定（0.2.169 的 `frontLaggyVerdict`）说「抖动轮的失败不算中继的账，换前置端点重来」，
可**两个中继早就被写进失败记忆了** —— 于是「换端点重来」的第二轮，同一批中继只拿到
`11s` 短窗（`nativeOpenVPNWarmupWindowDead`），两秒之内又全灭。判定与记账各说一套，
用户买到的是双倍的等待。

## 改法（一件事：抖动轮把本轮记账撤回来）

- `warpbackend` 新增本轮记账追踪：`beginWarmupRound` / `noteWarmupMarked` /
  `undoWarmupRoundMarks`（`ovpnMarkedRound`）；
- `verifyNativeOpenVPNEgress` 开头 `beginWarmupRound()`，写失败记忆时顺带
  `noteWarmupMarked(node)`；
- 抖动那一支（`egress_native_warp_openvpn.go` 的 `fw.laggy()`）判定成立后立刻
  `undoWarmupRoundMarks()`，并落一行
  `前置抖动轮：撤销本轮 N 个中继的失败记忆（…）—— 它们下次照旧拿满窗`。

**只撤本轮的**：上一轮前置健康时的满窗失败是有效证据，不许一起抹掉（`beginWarmupRound`
圈定范围，`TestUndoWarmupMarksOnlyTouchesThisRound` 钉住）。

## 用例（三条，已登记 ci.yml，CI 137 → 140 PASS）

| 用例 | 守什么 |
|---|---|
| `TestLaggyFrontUndoesWarmupMarks` | 撤销后记忆为空、顺序复原（不再垫后）、重复撤销是空操作 |
| `TestUndoWarmupMarksOnlyTouchesThisRound` | 上一轮的真账不许被本轮撤销带走 |
| `TestLaggyBranchUndoesMarksIsWired` | **接线合同**：抖动那一支必须调 `undoWarmupRoundMarks`（删掉即红 —— 前两条测不到这个回退） |

## 下版判据（下一份日志对着看）

1. 出现 `中继全灭但前置一直在抖…` 的轮次，下一行应有
   `前置抖动轮：撤销本轮 N 个中继的失败记忆（…）`；
2. 同一轮换端点后的第二次预热**应是满窗 20s**，不再是 11s；
3. 若抖动轮仍然「换端点后立刻全灭」，且窗口确实是 20s —— 那就是该批中继真的不行/或
   前置抖到这个程度本身不可用，与记账无关，下一步该动**抖动阈值与重试预算**（`frontLaggyMs`
   500ms、`frontHandoffTries` 2 次），不再动记忆。

## 同批仍排队（本版没动）

1. **上游地板 781 KB/s 太硬**：US 轮连拒 495/694 KB/s，白烧 41s（`已经等了 41s`）；
2. **US 池子只剩 2 个节点**（同国备选 1 个）→ 轮换无米可炊，第 4 次点击只剩 1 个候选；
3. **首连 `tunnel=n/a` 复现**：RU 轮 `egress=191KB/s tunnel=n/a verdict=tunnel_unreachable`
   —— 0.2.200 那个「tun 没把包交给内核」的形状出现在第一次连接上；
4. `mixed-port 复核` 被 `An error occurred in the delay test` 骗开（0.2.212 那轮的 US 分支没复现，
   但 0.2.211 日志里三次各 17s）。

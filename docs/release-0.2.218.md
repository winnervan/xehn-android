# 0.2.218 — 复核打错了出口

## 这份日志（0.2.217，2026-12-17 19:0x）的成绩

五轮：**28.9s ✅ / 32.8s ✅ / 32.0s ✅ / 81.1s ✗ / 26.9s ✅**（4/5）。

## 0.2.217 判据验收

| 判据 | 结果 |
|---|---|
| `备选出口 … 空闲超时 … 不记失败记忆` 出现，且**不**跟「已停止收包：10m0s 内不再选它」 | ✅（整份日志只有 1 次「已停止收包」，且是在用的那条） |
| 同国候选数不再因备选闲置缩水 | ✅ 5 / 5 / 5 / 4 / 2（上一份是 5→2 塌方） |
| 在用出口真死时仍照旧记账 + 切组 | ✅ |
| `forward_slow` | 仍有：本份日志出口 703 KB/s、east 侧 127 KB/s 的老形态 |

## 新的最大输法：81.1s 那轮，17 秒复核打错了出口

```text
[tunnel] [mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 15s idle      ← 活着的是备选
[tunnel] OpenVPN 出口：中继 ru-5.143.102.95-3872 未能起来（20s 内没能开始转发: Timeout）
[tunnel] OpenVPN 出口：中继 ru-46.48.243.10-1763 未能起来（20s …）
[tunnel] OpenVPN 出口：中继 ru-94.245.134.253-1189 未能起来（20s …）
[tunnel] OpenVPN 出口：中继 ru-192.162.42.23-1197 未能起来（20s …）
[tunnel] OpenVPN 出口：中继 ru-45.146.155.238-7757 未能起来（20s …）
[tunnel] 并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
[tunnel] OpenVPN 出口握手中…（17s，第 3 次）                                     ← 却在复核首选
[tunnel] 住宅出口没能起来（试了 5 个 OpenVPN 中继都没能开始转发 …）
[diag]   连接结束（成功=false） … 耗时=81.1s
```

0.2.174 的复核判据是「OpenVPN 层明明握过手/在保活，可 delay 探测全超时」——
可复核代码里固定用 `cands.AltName(0)`（首选）去打。**证据属于谁，就该查谁**：
这轮给出证据的是备选 `openvpn-exit~1`，复核却打 `openvpn-exit`，那 17 秒注定白烧。

## 改法（一件事：复核打在给出证据的那条）

- `openvpnWatch` 记 `evidencedExit`（最近一次 `handshake complete` / `sent ping packet` 的出口名）+ `nodeOfExit`；
- 新纯函数 `pickConfirmExit(cands, evidenced, evidencedNode)`：
  **证据属于本次候选集**就用它，否则退回首选（保持 0.2.174 旧行为）；
- 复核的 `switchNativeEgressExit` / `warmupNativeViaMixedPort` / `confirmEgressDataPlane` /
  `markNativeEgressReady` 全部改用选中那条及其节点 ID。

## 用例（CI 145 → 146 PASS）

`TestPickConfirmExit` 四种情况：证据在备选 → 打备选；证据不在候选集（上一轮内核的残响）→ 退首选；
没有证据 → 首选；`cands == nil` → 空。

## 下版判据（下一份日志对着看）

1. 出现 `并行预热全灭：改用 mixed-port 串行复核一次` 之后，若之前有 `[OpenVPN](openvpn-exit~N) sent ping`
   —— 复核打的就是那条 `~N`，且 `mixed-port 复核通过：中继 <该节点>` 或失败原因指向同一条；
2. 81s 级的轮次应缩到 **60s 级**（复核 17s 不再白烧；若复核成功则整轮变成功）；
3. 0.2.174 那类「只握一次 + 保活 + delay 全超时」的成功救回仍要照旧工作。

## 同批没动

- `forward_slow`（127 KB/s 隧道 vs 703 KB/s 出口）—— 下一刀候选：出口速度地板 + 一次换备选；
- 连接耗时整体 26.9–32.8s（比 15–22s 基准慢），本份日志里前置端点抽奖占了十几秒，
  上游地板 781 KB/s 仍会连拒 700 出头的端点；
- `awg: transport packet lined up with another msg type` 仍是已知现象，不是故障。

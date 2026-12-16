# 0.2.214 — 反复重握手的出口不是「delay 测不出」

## 这份日志（0.2.213 期间，2026-12-17 07:0x）的现场

三轮：67.7s ✗ / 25.7s ✅ / 18.4s ✅。成功那两轮很好（出口 1.63 MB/s、机房池子里挑出活的），
失败那轮把 0.2.174 复核门的最后一个漏洞照了出来。

## 0.2.213 判据验收

| 判据 | 结果 |
|---|---|
| 抖动轮后面出现 `前置抖动轮：撤销本轮 N 个…` | **0 次**（本轮前置一直健康：166 / 162 / 165 ms，没触发抖动判定） |
| 换端点后第二次预热是满窗 20s | **N/A**（同上，没有抖动轮） |
| 20s 满窗仍全灭 | ✅ 出现，且前置确实健康 → 这轮是**真死批** |

一句话：0.2.213 这刀本轮**中性**（不退化，也没被触发）。真正的成本还在别处。

## 失败轮的 17 秒：同一条出口一个窗口里握了 4 次

```text
[OpenVPN](openvpn-exit~2) handshake complete: … peer-id=163 …
[OpenVPN](openvpn-exit~1) handshake complete: … peer-id=133 …
[OpenVPN](openvpn-exit~2) handshake complete: … peer-id=165 …
[OpenVPN](openvpn-exit~1) handshake complete: … peer-id=24 …
[OpenVPN](openvpn-exit~1) sent ping packet after 11s idle
[tunnel] OpenVPN 出口：中继 us-89.187.173.169-1194 未能起来（出口在 20s 内没能开始转发: Timeout）
[tunnel] OpenVPN 出口：中继 us-89.187.173.174-1194 未能起来（出口在 20s 内没能开始转发: Timeout）
[tunnel] 并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
[tunnel] OpenVPN 出口握手中…（17s，第 3 次）
[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发 … 耗时=67.7s
```

0.2.181 的门只问一句「本轮**有没有**握过手」。这轮有 —— 但形状完全不对：
**peer-id 每次都不一样**，说明这条中继握上就掉、掉完再握。那是中继自己挂不住，
不是「delay 接口测不出这条链路」，复核接上去只能再等 17 秒得出同一个结论。

## 改法（一件事：把「反复」和「握过」分开）

- `openvpnWatch` 新增 `hsCount`（出口名 → 本轮 `handshake complete` 次数）与
  `repeatHandshake()` / `repeatHandshakeExits()`；
- **只数 `handshake complete`**，`sent ping packet`（保活）不算 —— 否则「隧道很稳」
  也会被数成「反复重建」；
- `egressMixedPortConfirmAllowed(knowsEvidence, sawHandshake, delayBroken, repeatHandshake)`：
  `delayBroken` 仍直接放行（接口废了与出口抖不抖无关），否则 `repeatHandshake` 一律跳过；
- 跳过时落一行点名日志：
  `并行预热全灭，且出口在本轮反复重握手（openvpn-exit~1、openvpn-exit~2 各 ≥2 次 handshake complete）：它不是「delay 测不出」而是自己挂不住，跳过 mixed-port 复核（省下一个窗口）`。

## 用例（CI 140 → 141 PASS）

| 用例 | 守什么 |
|---|---|
| `TestEgressMixedPortConfirmGate`（扩到 9 例） | 反复重握手 → 不复核；`delay` 报错仍复核；没握过手时反复与否结论不变 |
| `TestRepeatedHandshakeCounting` | 口径：1 次握手 + 多条保活 ≠ 反复；同一出口 ≥2 次 `handshake complete` = 反复，且点名到出口 |

## 下版判据（下一份日志对着看）

1. 出现「反复重握手…跳过 mixed-port 复核」的轮次，耗时应从 67s 级降到 **50s 级**（省一个 17s 窗口）；
2. 0.2.174 那种「只握一次 + 保活一直在发 + delay 全超时」的轮次**仍要照做复核**并打
   `mixed-port 复核通过：…其实在转发（delay 接口误判）` —— 不许被这一刀一起切掉；
3. 若失败轮仍 ≥60s，剩下的水分在「20s×候选 + 前置抽奖」这两段，下一刀动**整轮总预算**
   （0.2.185 的遗留：缺一个「这一轮最多等多久」的上限）。

## 同批仍排队

1. **上游地板 781 KB/s 太硬**（0.2.212 轮连拒 495/694，白烧 41s）；
2. **机房降级**：这次出口落在 `89.187.173.180 · DataCamp · AS60068 机房`，App 已打
   「当前出口是机房·共享…要家宽请选带家宽的」，但备选中继仍会把家宽首选换成机房
   （`classRankOf` 不许降级这条一直没落地）；
3. `候选 1/2 量不出速度（测速被取消），跳过` —— 0.2.204 修过的形状又露头（ranking 预算/取消）；
4. 首连 `tunnel=n/a`（0.2.212 轮 RU）尚未再验。

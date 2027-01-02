# 0.2.249 — 就绪等待/合并窗放宽到 3s；跳过探测时的报错文案

- 版本：`0.2.249`（versionCode 252）· 分支 `xehn-android`
- 回滚基线：`v0.2.248`；上一版说明 `docs/release-0.2.248.md`

## 1. P1 就绪等待与合并窗 2s / 2.5s → 3s

真机 0.2.248：#4/#5/#6（8.6.112.148:2408）全部在 2000ms 被取消，随后立刻用
前置心跳放行（839 / 1649 / 1340ms，RTT 仅 197–246ms）——握手正在完成，却被
2s 窗口掐断、再从头问一次。

| 常量 | 旧 | 新 |
|------|----|----|
| `waitWarpBaseReadyPerTryMs`（单次探测预算） | 2000ms | **3000ms** |
| `warpBaseReadyWindow`（新常量，就绪等待窗） | 2s | **3s** |
| `frontProbeTimeoutMs`（合并窗 / 单次交接探测） | 2500ms | **3000ms** |

- `frontHeartbeatTimeout` 保持 2500ms（心跳要过的只是一次普通 /delay，不用等冷启握手）；
  `frontProbeNowTimeout` 2700ms 满足 ≥ 2500+100，不变。
- 预期：稍慢的健康握手在一次连续 `/delay` 里落定，不再出现
  「就绪等待未成（2000/2001ms）→ 心跳 839/1649/1340ms」这一组合；
  「前置就绪（warp-base 可过数据，…ms）」的常见值会从 1400–1750ms 上移到 ~2–2.9s 区间。

## 2. P2 跳过探测时的报错文案

`probeWarpBaseDataPlane` 在 `attempts == 0`（就绪等待用满窗口、直接进心跳，
第 1 次探测被跳过）时，仍会拼出「第 1 次探测超时…跳过这次探测」。

- `frontProbeDeadFlaps` → 「就绪等待超时且内核已自报前置重握手 N 次（会话已断…）」
- `frontProbeDeadHeartbeat` → 「就绪等待超时且前置心跳也不通（整条链路在抖…）」
- `attempts > 0` 时两档文案保持原样（真机上「第 1 次探测超时」仍成立）。

## 关键文件

- `engine/egress_native_openvpn_connect.go`：`warpBaseReadyWindow`、`waitWarpBaseReadyPerTryMs`
- `engine/egress_native_warp_openvpn.go`：`frontProbeTimeoutMs`、attempts==0 文案
- `engine/front_watch.go`：`frontHeartbeatTimeout` 注释同步
- `engine/egress_front_skip_test.go`：跳过用例按 3s 窗更新 + 两条新用例

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿。
- 新增 `TestHandoffSkipMessageWhenNoProbeAttempted`（attempts==0 时错误含
  「就绪等待超时」且不含「第 1 次探测超时」）、
  `TestWarpBaseReadyWindowFitsColdHandshake`（窗口 ≥3s、单次预算 ≥ 窗口、
  合并窗 ≥3000ms）。
- Kotlin / APK 由 CI 编译验证。

## 真机验收

1. 再遇 #4/#5/#6 那种情况：汇总行应为
   `前置交接探测：总用时 Xms（就绪等待 3000ms，探测 0 次，窗口 3000ms，前置心跳 Yms）`
   或直接 `前置就绪（…，~2.5s）` / `探测 0 次`，不再出现 2000ms 被取消后重发；
2. 失败轮的「连接失败: …」里，若第 1 次探测被跳过（`探测 0 次`），应为
   「就绪等待超时…」而不是「第 1 次探测超时…」；
3. 成功率保持 5/5，引擎分项不明显劣化（窗口变长只在健康握手慢时发生）。

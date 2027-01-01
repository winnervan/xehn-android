# 0.2.239 — 连接困难审计建议落地（预算 / 并发 / TCP 自救 / 测速让路）

- 版本：`0.2.239`（versionCode 242）· 分支 `xehn-android`
- 回滚基线：`v0.2.238`（发版时确认 APK sha256）
- 状态：本地 Go 测试通过；CI 通过后真机复测，再手动打 tag / 发 Release

## 本版改动（AI Studio 连接困难审计的 5 条可见建议）

| # | 问题 | 处理 |
|---|------|------|
| 1 | 15s 总预算把 WARP 前置拨号压到 ≈5.75s，2.5s 握手只够试 2 个端点 | 无缓存端点（冷启动 / 缓存失效 / 重试）整轮 **26s** + 单端点握手 **3.5s**；缓存命中保持 15s / 2.5s；缓存命中的内核预算 `nativeCachedBudget` 9.8s → **14.3s** |
| 2 | 16 路并发握手风暴与 8s 总预算打架，8–12s 才握手的节点被误杀 | `nativeWarmupConcurrency = 5` 路滑动窗口（有候选返回就补下一条）；`nativeWarmupTotalBudget` 8s → **13s** |
| 3 | `buildWARPOpenVPNEgress` 边解析边截断，UDP 被限时 TCP 进不了候选 | 先解析全部候选 → `orderCandidatesByProto(parsed, tcpFallbackWanted())` → 再截断到 16 |
| 4 | 8s 截断让 `openvpnWarmupWorthMarking`(>11s) 恒 false；握手成功但 /delay 失败被直接放弃 | 13s 预算让满窗失败可进失败记忆；总预算用尽时若有「已握手、未反复重握手、delay 未坏」证据，再给 mixed-port **3s 复核窗口**，成功即放行 |
| 5 | FastHandoff 下 800KB/s 测速挤占拨号；补位池未过滤冷却且跨区；30m 跳过窗；UDP 占满名额 | `MinSpeedBps: 0`（连接期不设速度门槛）；`egressTopUpPool` 跳过失败/凭据冷却节点 + 锁定国家不跨区；`DEAD_SKIP_MS` 30m → **10m**；`OpenVpnNodePicker` 截断给 TCP 留 4 个名额 |

## 关键文件

- `engine/egress_native_warp_openvpn.go`：冷启动常量、`nativeRoundContextFor`、`buildWARPOpenVPNEgress`、`MinSpeedBps`、握手超时选择
- `engine/egress_native_openvpn_connect.go`：13s / 并发 5 滑动窗口、`tryMixedPortRecheck`、3s 复核窗口
- `engine/warpbackend.go`：`egressTopUpPool` 冷却过滤 + 禁跨区、`openVPNNodeCooling`、Connect 冷启动预算
- `app/.../NodeSpeedStore.kt`：`DEAD_SKIP_MS = 10 分钟`
- `app/.../OpenVpnNodePicker.kt`：`TCP_QUOTA = 4` / `withTcpQuota`

## 验证

- 本地：`gofmt`、`go build ./...`、`go vet ./...`、`go test -count=1 ./...` 全绿。
- 更新测试：`TestNativeRoundHardDeadline`、`TestCandidateBudgetPreservesQuickCheck`、
  `TestCandidateWarmupTotalBudgetCapsAt13s`、`TestWarmupAndConnectBudgetsPinned`、
  `TestWARPEgressHandshakeTimeoutIs2500ms`、`TestNativeEgressParallelSlotsAreSixteen`、
  `TestNativeCachedHandoffSharesReadinessAndReservesVerify`、两个补位池测试（改为同国上限 12）。
- Kotlin / APK 由 CI 编译验证（本地无 Android SDK）。

## 真机验收（待用户确认）

1. 冷启动 / 缓存失效时日志显示整轮预算 26s，前置不再卡在 ≈5.75s；
2. 候选预热日志显示「并发上限 5」，成功轮 ≤13s 出结果；
3. UDP 被限速的网络上，WARP+OpenVPN 能通过 TCP 中继连上；
4. 握手成功但 /delay 判失败的轮次，日志出现「mixed-port 复核通过」并连上；
5. 连接期不再出现 800KB/s 测速拖慢；锁定国家时不再跨区补位。

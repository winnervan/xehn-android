# 0.2.230 — 连接速度优化（WARP 端点缓存、出口 8 路并行首个即用、阶段耗时、总预算 25s）

- 版本：`0.2.230`（versionCode 233）· 分支 `xehn-android`
- 状态：**未发布**（未打 tag / 未发 Release）；本版改动已并入 `0.2.231`，以 `docs/release-0.2.231.md` 为准
- 回滚基线：`v0.2.229`（APK sha256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`）

本版只改「连接速度」，不动其他功能。用户验收：成功轮 ≤10s、失败轮 ≤30s 报错
（真机 3 轮日志为准）；只写行为测试，不写源码字符串断言。

## 1. 上次成功的 WARP 端点（24 小时过期）
- `lastGood` 记录改为 `{addr, at}`；`preferEndpoint` 超过 24h 视为无缓存；
  `rememberEndpoint` 每次成功刷新时间；旧格式纯字符串 / 无时间戳的记录在加载时按过期处理。
- 命中缓存后的快路径（`warp/session.go`）：Prefer 端点握手 + 出口验证通过即接受，
  **不再量速**，也不再为它跑 fd 模式的 15s 上游预扫描；失败才走完整试检
  （速度地板、复测、回退最快都保留）。

## 2. 出口候选 8 路并行、首个通过即用、测速后台化
- `nativeEgressAltCount` 4 → 7（`1 + 7 = 8` 个候选同时握手）；Kotlin
  `OPENVPN_GROUP_CAP` 8 → 10（必须仍大于并行宽度，失败记忆重排才有效）。
- `verifyNativeOpenVPNEgress`：任一候选预热通过 → 立刻 `switchNativeEgressExit`
  → `confirmEgressDataPlane`（出口校验）→ 通过即 `return nil`。
  删除 `collectC` 收集窗和 `rankWarmedRelays`（按实测速度排名）；
  首个候选校验失败才继续等下一个通过结果。
- 测速改为 `measureRelayedSpeedBackground`：连接返回后后台跑一次
  `MeasureViaLocalSocksTuned`，只写一行 `[耗时] 后台测速 …` 日志，不参与选路。

## 3. 阶段耗时日志
- `[耗时] WARP 试检 <ms>（端点 …）`（warp/session.go，接受端点时）
- `[耗时] 候选握手 <ms>（首个通过 …，并行 N 个候选）`
- `[耗时] 出口校验 <ms>（节点）`

## 4. 失败轮预算
- `connectNativeOpenVPNWARPMode` 入口设总 deadline
  `nativeWARPModeConnectBudget = 25s`（外层已有更短 deadline 时沿用）；
  到点错误包装为「连接超时（预算 25s 内没能连上）」，保留 `errors.Is` 链。
- 纯 WARP 路径 `connectPlainWARP` 的拨号预算 60s → 25s。

## 测试
- `engine/endpoint_ttl_test.go`：24h 阈值、旧格式过期、成功刷新时间戳。
- `engine/egress_first_warm_test.go`：假控制器 httptest 跑真实
  `verifyNativeOpenVPNEgress` —— 首选 504、~1 号 150ms 通过、~2 号 2.5s 后才通过且
  「延迟更小」；断言 <1.5s 返回、选中 ~1、出口组只切一次、两条耗时日志齐全。
- `engine/warp/prefer_first_test.go`：Prefer 端点/端口排第一位（含 PreferList、KnownBps）。
- `TestNativeEgressParallelSlotsAreEight`：并行槽位 = 8。
- 删除源码字符串断言：`TestRelayRankIsWiredIntoWinnerPath`、排名排序用例。

## 验收（真机复测待做）
1. 成功轮 ≤10s（含缓存命中与走完整试检两种情形）。
2. 失败轮 ≤30s 报错，文案明确。
3. 日志出现 `[耗时] WARP 试检`、`[耗时] 候选握手`、`[耗时] 出口校验` 三行毫秒数。
4. 缓存 24h：成功连接后重启再连，首选上次端点；超过 24h 不再优先。

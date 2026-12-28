# XEHN handoff

## 版本/分支
- 分支 `xehn-android` · 版本 `0.2.230`（versionCode 233）
- 回滚基线：`v0.2.229`（APK sha256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`）；更早 tag/Release 保留不动
- 已 push（head `3c6b421`），CI run `52280698737` 全绿（engine / apk ok，frontlive skipped）；**未打 tag / 未发 Release**（等真机复测）
- 上一版交接：`archive/handoff-0.2.229.md`

## 未完成 / 下一步
1. 真机 3 轮复测（装 run `52280698737` 的 `xehn-apk` 产物）：成功轮 ≤10s、失败轮 ≤30s 报错；日志有
   `[耗时] WARP 试检`、`[耗时] 候选握手`、`[耗时] 出口校验` 三行毫秒数。
2. 真机通过后才打 tag `v0.2.230`、发 Release（资产 `xehn-0.2.230.apk`）。

## 本版改动（只改连接速度，不动其他功能）
- 上次成功 WARP 端点缓存 24h 过期（`lastGood` 改 `{addr,at}`；旧格式按过期）；命中缓存
  直接用：握手 + 出口验证通过就接受，不量速、不等 fd 预扫描 15s；失效才走完整试检。
- OpenVPN 出口候选并行 8（`nativeEgressAltCount=7`；Kotlin `OPENVPN_GROUP_CAP=10`）；
  首个预热通过 → 切出口 + 出口校验 → 通过即用；删 `rankWarmedRelays`/收集窗。
- 测速挪到连接后后台（`measureRelayedSpeedBackground`），只写日志不参与选路。
- 总预算 25s（`nativeWARPModeConnectBudget`；纯 WARP 60s→25s）；到点报
  「连接超时（预算 25s 内没能连上）」。
- 行为测试：`engine/endpoint_ttl_test.go`、`engine/egress_first_warm_test.go`、
  `engine/warp/prefer_first_test.go`；`go test ./...` + `go vet ./...` 全绿。

## 风险
- 并行宽度 8：手机上 8 条 OpenVPN 同时预热的内存/流量/并发登录代价（AUTH_FAILED
  已按并行瞬态处理）；首个通过但出口校验失败的候选会增加一轮等待。
- 后台测速在连接返回后仍用 `report` 打日志（`session.logf` 线程安全）；断开后仍会写一行。
- 缓存命中快路径跳过量速：命中端点可能比上一轮慢（用户要求「通了直接用」）。

## 验收标准
- 成功轮 ≤10s（真机 3 轮日志）；失败轮 ≤30s 报错。
- 三行 `[耗时]` 日志各一行、毫秒准确。
- 缓存 24h：成功连接后重连首选上次端点；过期后不再优先。

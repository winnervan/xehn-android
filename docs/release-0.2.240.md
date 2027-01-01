# 0.2.240 — 第二轮连接审计落地（缓存端点重试 / 双握手 / 异步校验 / 测速后台化 / 出站瘦身）

- 版本：`0.2.240`（versionCode 243）· 分支 `xehn-android`
- 回滚基线：`v0.2.239`（发版时确认 APK sha256）
- 状态：本地 Go 测试与纯 JVM 测试通过；CI 通过后真机复测，再手动打 tag / 发 Release

## 本版改动（AI Studio 第二轮连接审计 5 条）

| # | 级别 | 问题 | 处理 |
|---|------|------|------|
| 1 | P0 | 缓存端点判 cold=false，前置 7.5s 撞 frontDeadline 且不摘端点（第 2 次点击 7478ms 直接失败） | `probeWarpBaseDataPlane` 窗口用尽包成 `errWarpBaseNoDataPlane`（保留 `DeadlineExceeded` %w 链）→ 摘端点、换端点重试；整轮统一 26s，缓存首轮仍掐在 15s 内，重试轮 26s / 3.5s |
| 2 | P0 | wg/awg 前置双 WireGuard 握手（成功轮前置交接 6.0s / 2.5s） | 新增 `warp.Options.SkipPreferVerify`：缓存端点首轮跳过 netstack 握手+出口验证，交内核 wireguard 出站做**单次**握手探测；失败下一轮回落完整试检 |
| 3 | P1 | 1s 出口快判 100% 超时（1005ms / 1002ms，白等 1s） | 删除 `confirmEgressDataPlaneQuick` 同步等待，连上即放行；后台 trace 复核写 `egressLeak` 熔断保留；`nativeExitReserve` 7s→6s |
| 4 | P1 | 外围隐藏 1.3–2.0s + 末轮测速固定占 4.7s（19841/22244ms） | `ConnectClickTiming` 补预注册 / 建tun等 / 拨号到连上分项；`measureExitBps()` 与按速选点移到可取消后台协程 `postConnectSpeedJob`，计费网络跳过测速；换点仍走 `scheduleAutoSpeedSwitch` 重建流程（周期内最多 3 次） |
| 5 | P1/P2 | 低频关键日志行缺失 + 出站候选过多 | `FileLogPolicy.CONNECT_TRACE` 落盘「端点命中 / 前置交接后数据面 / 摘掉端点 / mixed-port 复核」；`nativeEgressAltCount` 15→7（8 个候选，5 路并发不变） |

## 关键文件

- `engine/egress_native_warp_openvpn.go`：探测超时包装、per-try 预算（缓存 14.3s / 重试 26s）、`SkipPreferVerify` 接线
- `engine/warp/session.go`：`Options.SkipPreferVerify` + 缓存端点直连快路径
- `engine/egress_native_openvpn_connect.go`：异步出口校验、8 个候选、预算不再预留 1s
- `engine/warpbackend.go`：Connect 整轮统一 26s
- `app/.../WarpVpnService.kt`：`startPostConnectSpeedAssess` / `assessPostConnectSpeed` / `isMeteredNetwork` / `postConnectSpeedJob`
- `app/.../ConnectClickTiming.java`：预注册 / 建tun等 / 拨号到连上 分项
- `app/.../FileLogPolicy.java`：`CONNECT_TRACE` 分类

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿（engine / subout / warp）。
- 新增测试：`TestFrontProbeTimeoutWrapsNoDataPlane`。
- 更新测试：`TestCandidateBudgetPreservesQuickCheck`、`TestNativeEgressParallelSlotsAreEight`、
  两个补位池测试（8 个候选）、`TestEgressProbeVerifyNoReset`、异步熔断测试、
  `TestAutoSpeedWatchWiring`、`TestWARPEgressHandshakeTimeoutIs2500ms`、`endpoint_cache_test` 容错。
- 纯 JVM：本地 `javac`/`java` 通过 `ConnectClickTimingTest`、`FileLogPolicyTest`。
- Kotlin / APK 由 CI 编译验证（本地无 Android SDK）。

## 真机验收（待用户确认）

1. 第 2 次点击（缓存端点已坏）日志出现「前置探测窗口用尽」→「前置 … 本轮不成立：换端点重来」，
   不再 7.5s 直接失败；
2. 命中缓存的成功轮日志出现「端点命中缓存 …：跳过 netstack 预验」，前置交接耗时下降 1.5–3s；
3. 成功轮不再出现「出口校验 1005ms / 1002ms」，连接耗时少 ≈1s；
4. 点击耗时日志带「预注册 / 建tun等 / 拨号到连上」分项，连上后 connectJob 不再被 4.7s 测速占住；
5. 导出日志里能看到「端点命中 / 前置交接后数据面 / 摘掉端点 / mixed-port 复核」四类行。

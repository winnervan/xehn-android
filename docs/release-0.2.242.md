# 0.2.242 — 第四轮连接审计落地（缓存命中入口短路 / 10s 盲区拆分 / 交接细分 / 文案）

- 版本：`0.2.242`（versionCode 245）· 分支 `xehn-android`
- 回滚基线：`v0.2.241`（发版时确认 APK sha256）
- 状态：本地 Go 测试与纯 JVM 测试通过；CI 通过后真机复测，再手动打 tag / 发 Release

## 本版改动（AI Studio 第四轮连接审计 4 条）

| # | 级别 | 问题 | 处理 |
|---|------|------|------|
| 1 | P0 | `SkipPreferVerify` 命中缓存后仍白建白拆整套 WG/netstack（前置 217/179ms 通过，前置交接 6462/5209ms） | `warp.Dial` 入口直接短路返回 `&Session{Endpoint: Prefer}`；删除 `dialWGTunnel` 里的旧短路；新增两个行为测试 |
| 2 | P0 | 首连隐藏 10.04s 盲区（引擎 Connect 6.4s，拨号到连上 16.4s） | `ConnectClickTiming.picked()` 标记；点击耗时拆成「节点准备」与「引擎连接」；两处 `connectSafely` 前打点 |
| 3 | P1 | 细分前置交接与建tun等 838/878ms | 连接分项七项：「前置拨号」（warp.Dial/链准备）+「前置探测」（数据面探测）；`establishTun` 单打耗时行（fd/MTU/forMihomo） |
| 4 | P2 | 硬编码「30 分钟」 | 改为引用 `NodeProbeStore.DEAD_SKIP_MS / 60_000`（当前 10 分钟） |

## 关键文件

- `engine/warp/session.go`：`Dial` 入口短路 + 删除循环内旧短路
- `engine/connect_timing.go`、`egress_native_warp_openvpn.go`、`warpbackend.go`：`connectStageDial` / `connectStageFront`
- `app/.../ConnectClickTiming.java`、`WarpVpnService.kt`：`picked()` 计时、
  `establishTun` 包装（`establishTunRaw`）、文案引用 `DEAD_SKIP_MS`
- `engine/warp/skip_verify_test.go`：新测试

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿（engine / subout / warp）。
- 新增：`TestDialSkipPreferVerifyShortCircuits`、`TestDialSkipPreferVerifyNeedsEndpoint`。
- 纯 JVM：`javac`/`java` 通过 `ConnectClickTimingTest`、`FileLogPolicyTest`、
  `AutoSpeedSwitchPolicyTest`。
- Kotlin / APK 由 CI 编译验证（本地无 Android SDK）。

## 真机验收（待用户确认）

1. 第 3/4 次（缓存命中）连接：日志「端点命中缓存…跳过 netstack 预验」之后前置交接
   不再出现 5–6s 的空白（应 ≈ 探测耗时 + 内核启动）；
2. 点击耗时日志出现「节点准备 Xms，引擎连接 Yms」两段，10s 盲区有明确归属；
3. 连接结束分项出现「前置拨号 / 前置探测」两行，另有一行
   「establishTun 耗时 Xms（fd=…，MTU=…，forMihomo=true）」；
4. 候选全空提示显示「10 分钟内」而不是「30 分钟内」。

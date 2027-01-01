# 0.2.241 — 第三轮连接审计落地（前置探测合并 / 建 tun 移出主线程 / 恢复免额 / 预注册并行）

- 版本：`0.2.241`（versionCode 244）· 分支 `xehn-android`
- 回滚基线：`v0.2.240`（发版时确认 APK sha256）
- 状态：本地 Go 测试与纯 JVM 测试通过；CI 通过后真机复测，再手动打 tag / 发 Release

## 本版改动（AI Studio 第三轮连接审计 4 条）

| # | 级别 | 问题 | 处理 |
|---|------|------|------|
| 1 | P0 | 三段串行探测造成前置交接 7676ms（waitWarpBaseReady 2s → 探测 2.5s → fw.probeNow 2.5s），probeNow 成功也不返回 | 就绪等待与第 1 次交接探测共用一个 2.5s 窗口；`frontProbeOK` 直接放行；`waitReady` 签名改为 `func(context.Context) int` |
| 2 | P0 | 退出重连时 建tun等 1986ms 主线程阻塞（establishTun + e.set* + refresh） | `startConnect` 改 suspend，整段挪进 `Dispatchers.IO`（`startConnectBlocking`）；主线程只留 `startForegroundSafely()` |
| 3 | P1 | 前置健康、候选全灭轮被误标「本地失效恢复过渡期」 | `recoveryFreePending` 只在 `localSessionFailure` 或错误含「前置」时消费；前置健康全灭时 App 下次直接选同国 TCP 候选，引擎写 TCP 优先标记（含预算用尽分支） |
| 4 | P1/P2 | 首连冷启 预注册 1369ms；重复的「跳过 netstack 预验」日志 | 本地凭据已有时 `prepareAccounts` 与建 tun 并行（`pendingPrepareJob` + connect 前 join）；删除引擎侧重复日志行 |

## 关键文件

- `engine/egress_native_warp_openvpn.go`：`probeWarpBaseDataPlane` 合并窗口 + `frontProbeOK` 放行 + 去重日志
- `engine/egress_native_openvpn_connect.go`：`frontHealthyForTCP` + 预算用尽/全灭写 TCP 优先
- `engine/front_ready_test.go`、`front_tcp_fallback_test.go`：新测试
- `app/.../WarpVpnService.kt`：`startConnect`/`startConnectBlocking`、`pendingPrepareJob`、
  `hasLocalAccountCredentials`、`isAllCandidatesDead`、恢复免额条件、TCP 候选优先

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿（engine / subout / warp）。
- 新增：`TestFrontProbeHeartbeatOKReleasesImmediately`、`TestFrontHealthyForTCP`。
- 纯 JVM：`javac`/`java` 通过 `ConnectClickTimingTest`、`FileLogPolicyTest`。
- Kotlin / APK 由 CI 编译验证（本地无 Android SDK）。

## 真机验收（待用户确认）

1. 第 2 次点击（退出重连）：
   - 前置交接不再出现 7.6s 级耗时；日志有「前置心跳探测成功…直接放行」；
   - 点击耗时里的「建tun等」不再出现 ~1.9s（原主线程阻塞）；
2. 前置健康、整批候选超时的轮次不再出现「本地失效恢复过渡期」提示，
   下一次直接试同国 TCP 候选（日志有「候选整批没通过且前置健康：下次直接试 TCP 候选」）；
3. 本地凭据存在时首连不再等「预注册」完成，日志少了重复的「跳过 netstack 预验」行；
4. 长稳观察：`startConnect` 移 IO 后无 ANR/无状态错乱（连点、断开重连、自动换点）。

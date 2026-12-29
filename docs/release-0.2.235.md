# 0.2.235 — 前置与账号稳定性六项 + 单次点击累计耗时

- 版本：`0.2.235`（versionCode 238）· 分支 `xehn-android`
- 回滚基线：`v0.2.229`（APK sha256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`）
- 状态：本地行为测试通过，真机复测待做；未打 tag / 未发 Release

## 1. 前置超时与断网恢复不再清除 WARP 账号

- `accountRelatedFailure` 把超时类文本（timeout / timed out / deadline exceeded /
  超时 / 前置交接后数据面不通）排除在账号失败之外；`finishAccountAttempt` 统一归因，
  额外排除 `context.DeadlineExceeded`、实现 `Timeout()` 的错误、`errTunEstablish`、
  `errWarpBaseNoDataPlane`、本机故障证据，以及本地会话失效恢复全程。
- 失败时只把 `accountFailStreak` 清零或保持，并退出 `recoveryAttemptActive`；只有
  连续两次明确的凭据拒绝才调用 `resetWARPAccount`。旧 `accountJSON` 和
  `account.json` 不再因普通前置超时被删除。

## 2. 注册失败不靠换节点重复注册

- `warp.ErrRegistration` 包装注册重试失败，`Engine.Connect` 把
  `errors.Is(err, warp.ErrRegistration)` 写入 `Snapshot.RegistrationFailed`；每次新
  连接开始清零。
- App 的 `EngineBridge.prepareAccounts` 返回 `Boolean`。预注册失败时只调一次
  `teardownAfterFailure`，不建立 tun、不进入节点循环。
- `connectLoop` 在自动恢复/热切换路径看到 `state == "error"` 且
  `registrationFailed` 时直接结束本次连接的节点轮换，避免每个节点都重跑 10s 注册。

## 3. 2.5s 握手上限真正生效

- `endpointHandshakeBudget` 不再把短预算夹到 3s，改为
  `min(handshake, rest / wantTries)`；剩余时间 ≤0 时返回 0，调用方按
  `context.DeadlineExceeded` 退出。
- 缓存命中端点与后备端点握手都实测按 2.5s 上限传入，不再出现日志写「预算 3s」。
- 握手成功/失败日志打印实际值与上限（`实际预算 2.5s，上限 2.5s`），
  缓存命中与后备端点都可用日志直接核对；`session.go` 的 `b < 3*time.Second`
  下限已删除（该文件仅剩的 3s 定时器是连上后测速采样延迟，与握手无关）。

## 4. 前置探测绑定整轮 context，15s 硬上限

- `nativeRoundContext` 在 `Connect` 入口创建（早于账号准备），预算
  `nativeWARPModeConnectBudget = 15s`，预留 `nativeCleanupReserve = 500ms`，
  deadline 为 14.5s；子阶段再次调用不会刷新 deadline。
- 账号准备、WARP 拨号、内核就绪、数据面探测、候选预热、出口切换与快判全部接收该
  context；阻塞在控制器、TLS 或延迟探测上的请求会被父 deadline 取消并返回，不再
  等到各自的 5s/20s 窗口结束。
- 超时错误统一附带「连接超时（预算 15s 内没能连上）」。

## 5. 前置交接优化，给候选与校验留时间

- `waitWarpBaseReady` 从 10s 缩短为至多 2s，返回已验证的 `/delay`；
  `probeWarpBaseDataPlane` 直接复用这条证据，一次交接只探测一次 `warp-base`。
- `nativeExitReserve = 6s + 1s`、`nativeKernelReserve = 1.75s` 从整轮时间里截出
  前置拨号窗口；候选窗口再按 `min(8s, 剩余时间 - 1.1s)` 截断，给切换与 1s 快判
  留时间；缓存命中轮 deadline 为 9.8s。
- 静默预热不再每路重新等待 `warp-base`，16 路候选共用一次前置就绪结果。

## 6. 单次点击到最终成功/失败的累计耗时日志

- 新增 `ConnectClickTiming`（`SystemClock.elapsedRealtime` 毫秒，单调时钟）：
  `beginRound` 记第几轮，`connected` 记真正连上的时刻，`finish` 只生效一次。
- 主界面与快捷磁贴把点击起点通过 `EXTRA_CLICK_STARTED` 传入 `WarpVpnService`；
  热切换/看门狗重建不伪造点击。
- 成功日志：
  `[耗时] 单次点击连接结束（成功，尝试 N 轮）累计 Xms`；
  若连上后测速/择优还换了节点，附加
  `（含末轮测速决策 Yms）`。
- 失败/取消/离线拒绝/预注册失败/建 tun 失败都会输出对应的「失败」或「取消」行，
  `finish` 幂等，防止重复收尾。

## 测试

- `go test -count=1 ./...`：根包、`warp`、`subout` 全部通过。
- `go vet ./...`：通过。
- `javac` 编译并运行 `ConnectClickTimingTest`：通过。
- 以下行为用例如下：
  - `TestAccountAttemptTimeoutAndRecoveryPreserveCredentials`
  - `TestRegistrationFailureStopsNodeRotation`
  - `TestEndpointHandshakeBudget`、`TestCachedEndpointMissFallsBackToFullScan`
  - `TestNativeRoundHardDeadline`、`TestNativeRoundCancelsBlockedController`
  - `TestNativeCachedHandoffSharesReadinessAndReservesVerify`、
    `TestCandidateBudgetPreservesQuickCheck`
  - `ConnectClickTimingTest`

## 验收标准

- 断网恢复与普通前置超时不重置 WARP 账号，旧凭据保留。
- 注册失败只收尾一次，不因换节点重复发起注册。
- 2.5s 握手预算实际生效，日志与测试都不再出现 3s 下限。
- 失败轮 ≤15s；缓存命中成功轮 ≤10s。
- 每次点击最终只有一行累计耗时，成功/失败/取消和轮数可区分。

## 风险

- 2.5s 单端点握手窗口比旧行为短，极慢但可用的端点可能被提前放弃；按真机健康
  端点 0.6–0.9s 实测，暂不调宽，后续如需按日志回调。
- 候选预算取整到毫秒，极接近 deadline 的慢候选会被提前取消；这是为快判窗口
  让路的有意取舍。
- 0.2.230–0.2.234 均未打 tag / 未发 Release，本次仍沿用，真机通过后再统一处理。

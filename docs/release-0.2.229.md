# 0.2.229 — 停止后取消旧长任务、断开复位出口守卫与 0.2.228 观察项复核

- 版本：`0.2.229`（versionCode 232）· 分支 `xehn-android` · 发版代码提交 `4daad39`
- CI：run `52054944572`（head `4daad39`）success（engine / apk ok，frontlive skipped）；
  之后只改 md（`paths-ignore` 命中），不触发新 run，APK 与本 tag 代码一致
- 真机复测：2026-12-27 通过，三项守卫修复全部命中，无阻塞项
- 发布资产：`xehn-0.2.229.apk`（91 MB）· sha256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`
- 资产来源：run `52054944572` 的 `xehn-apk` artifact，签名 v1 / v2 / v3 均通过，含 `psiphon/client.config`，
  `versionCode='232' versionName='0.2.229'`

0.2.228 已发布并完成真机冒烟；本版按 0.2.228 遗留观察项做最小修复，另修一处
真机新发现的守卫复位缺失。回滚基线：`v0.2.228`（最新已验证正式版，2026-12-27
确认口径，CHANGELOG / release 文档 / handoff 三处一致）；不动更早的 tag/Release。

## 1. 断开/停止时取消刷新、测速长任务

0.2.228 发布后日志里出现过：连接满 200s 被强制收尾后，仍有
`WARP 前置 60s 无可用端点` 一类日志在刷。核对后确认：

- 刷新节点、真握手测速这类长任务用的是自己的 ctx（`context.WithTimeout(context.Background(), …)`），
  内部会建一条 60s 预算的 WARP 前置；
- 它们虽然会在连接开始时被 `cancelLongTask` 让路，但**用户点断开/停止时不会取消**；
- `Engine.Disconnect` 对 `idle` 状态直接返回，因此空闲时正在跑的测速连取消入口都走不到。

改动：

- `Engine.Disconnect` 入口统一调用 `e.CancelLongTask()`（放在 idle 早退之前）；
- 覆盖 App 停止服务、系统撤销 VPN 授权、协议热切换等所有走 `disconnect()` 的路径；
- 长任务被取消后立即释放令牌（`tryLongTaskCtx` 的 ctx 监听），界面可以马上再次测速。

## 2. 断开后复位「当前出口不测」守卫

真机日志（2026-12-27，订阅模式 + OpenVPN 出口）发现：断开后对当前出口节点点
「测握手 + 速度」，节点被永久拦截，界面还显示「本轮没有拿到结果（引擎忙或调用失败）」。

根因：

- 守卫是 `warpBackend.openvpnIDs`（`isCurrentEgress` / `probeSkipLiveIDs`），
  写入点在连接时的 `SetOpenVPNExit`；
- 原有清除只在**下次连接**时发生（出口关闭 / 换出口 / 候选为空），
  **断开路径完全不碰它**，会话停止后守卫仍把上一轮用过的出口当「在用」；
- 引擎预检全跳过时返回空结果无错误，Kotlin 把空结果一律渲染成「引擎忙或调用失败」，
  把「预检跳过」误报成失败。

改动：

- 新增 `warpBackend.clearOpenVPNExit()`（只清 `openvpnIDs`，保留
  `openvpnWanted/Label/Country` 用户选择，下次连接由 Kotlin 重新 `SetOpenVPNExit` 写回）；
- `Engine.Disconnect` 在 idle 提前返回**之前**调用（idle 断开也照清）；
- 全跳过分支返回哨兵 `errProbeSkippedCurrentExit`，`Engine.TestOpenVPNNodes`
  映射为 `{"ok":true,"skipped":true}`；
- Kotlin `EngineBridge.testOpenVpnNodes` 返回可空，跳过时提示「当前出口在用，本轮测速已跳过」；
  `SettingsScreen` 对 null（跳过）与空列表（失败）分开处理。

**连接中不测当前出口的保护不变**（同证书二次登录会踢掉在用会话，见
`probeSkipLiveIDs` 取证说明）。

## 3. 观察项复核（不改代码）

### 3.1 200s 强制收尾是否可缩短

维持 200s。依据：

- 赛风引擎侧总预算 150s，单轮建隧道窗口最多 60s，订阅出口预算 150s；
- 0.2.60 曾压到 100s，结果赛风「两轮上游各 60s + 建隧道」还没跑完就被强制收尾；
- 「不卡死」靠每 10 秒进度日志 + 点断开随时取消 + 本次的断开取消长任务，而不是靠掐短预算。

### 3.2 独占登录连续两次 AUTH_FAILED 冷却（可选真机覆盖）

沿用 0.2.228：并发预热 / 批量探测按瞬态不冷却；独占登录连续 2 次才写 10 分钟冷却，
成功后清零。该路径由 `TestAuthFailedTransientNotCooled` 覆盖；真机是否命中取决于网络，
本版不强行构造，不阻塞发布。

## 测试

- 新增 `TestDisconnectCancelsRunningLongTask`：idle 与 connected 两种状态下调用
  `Disconnect`，断言已注册的长任务 ctx 均被取消；
- 新增 `TestClearOpenVPNExitGuard`（连接中跳过 → 断开后可测、wanted/Label/Country 保留）、
  `TestDisconnectClearsCurrentExitGuard`（idle 断开也清）、
  `TestTestOpenVPNNodesAllSkippedReturnsSentinel`；
- 本机 `go test -count=1 ./...`、`go vet ./...` 全绿；`-race` 由 CI 执行。

## 真机复测（2026-12-27，通过）

三项守卫修复全部命中，无阻塞项。

### 1. 连接中测当前节点

- 多次点击均被预检跳过：
  `[probe] 当前出口的 1 个节点本轮不测（同一份证书二次登录会踢掉正在用的会话）：kr-220.116.244.110-995`；
- 界面显示 `当前出口在用，本轮测速已跳过（先断开或换一个出口再测）`；
- 不再出现「本轮没有拿到结果（引擎忙或调用失败）」；当前连接未受影响（无 ping-restart、无断连）。

### 2. 断开后测当前节点

- 收尾 `connected -> stopping -> idle`，`断开后 fd=221 goroutines=29`；
- 随后同一节点进入探测：`[probe] 准备测 1 个节点的真实握手…`、
  `握手测试 1/1：kr-220.116.244.110-995 握手成功 3144ms`、`握手测试完成：1 个节点里 1 个能握手`；
- 速度未出数显示「没有收到数据（状态: HTTP 429）」属 Cloudflare 限流，不是守卫拦截。

### 3. 重连后守卫重新生效

- 重连由备选 `kr-218.236.71.167-995` 胜出（943 KB/s，出口 `218.236.71.126` KR）；
- 再测当前节点仍提示跳过，与连接中一致。

### 4. 既有项回归正常

- 8s 排名测速：799 / 279 / 559 KB/s → 选 799（点选节点）；断网重连后 429 / 337 / 943 KB/s → 选 943（备选）；
- 备选中继读数归属正确：`备选中继跑赢了预热，读数记给它，不记给点选的 …`；
- 显式关闭旧出站 10–14 个；单「内核」前缀、代际日志（第 7–12 代）正常；短窗 11s 不记失败记忆；
- AUTH_FAILED 大规模并发瞬态：129 节点测速出现 24 个 AUTH_FAILED，全部按瞬态处理，无冷却；
- 连续 3 轮候选全灭 → 清空失败记忆、满窗 20s 重试；
- 断开 / 退出无残留。

### 未命中（不阻塞本版，由单测覆盖）

- **断开取消长任务**：本轮断开时没有正在跑的刷新 / 测速长任务（测速为即时预检跳过），
  该路径继续由 `TestDisconnectCancelsRunningLongTask` 覆盖，真机留待下次补验；
- **独占登录连续两次 AUTH_FAILED 冷却**：真机未命中，由 `TestAuthFailedTransientNotCooled` 覆盖
  （网络相关，不强行构造）。

## 非阻塞观察（记入 0.230）

1. 守卫提示显示的节点名是 `openvpnIDs[0]`（点选首选），不是实际胜出的备选节点；判定正确，
   提示应改为显示实际在用 / 胜出出口（`evidencedExit`）。
2. 一次日志出现 `session: 状态 connecting 不能转到 connecting` 状态机竞态，后续未复现，留观。
3. 一次日志新内核使用 `tun1` 而非 `tun0`，后续未复现，留观。
4. 断网场景曾走旧「出口长时间无数据，自动重连」路径，未触发 0.227 本地失效识别文案；
   需确认「出口数据面连续 3 次探测失败」是否应纳入本地失效分类。
5. 日志导出偶发末尾截断，需确认是导出截断还是退出 / 崩溃。

## 发布结论

守卫修复三项已真机验证通过，无阻塞项。回滚基线 `v0.2.228`，发布资产 `xehn-0.2.229.apk`。
打 `v0.2.229` tag 并建 GitHub Release（发布凭据由用户确认），发布后用正式包做一次
连接 / 断开 / 重连轻量冒烟。

发布时核对：`sha256sum xehn-0.2.229.apk` 应为
`86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`。

## 风险

- 仅加一处取消调用，不改握手/重试预算；若长任务正处于不响应 ctx 的阻塞调用中，
  ctx 会先取消、goroutine 可能稍后才退出（令牌已提前归还，不会卡界面）。
- 守卫复位只清 `openvpnIDs`，不动用户选择；若断开后用户不重连而直接测速，
  该节点恢复可测正是本次目标行为。

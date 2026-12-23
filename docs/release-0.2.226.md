# 0.2.226 — 系统停止/断网后不再需要重启 App

## 根因（真机日志 + 只读排查）

0.2.225 真机日志里，系统 O-stop 或底层断网之后同进程再连接反复出现：

```text
[WG](warp-base) Handshake did not complete after 5 seconds, retrying (try 11)
[WG](warp-base) connection closed: read packet: read udp 192.168.x.x:…->8.6.112.x:2408:
                use of closed network connection
[WG](warp-base) Failed to send junk packets: write udp …: write: operation not permitted
```

而重启 App（新进程）后同一网络立刻正常。定位到两个根因：

1. **「已重置本地 WARP 账号」实际没生效**：重置只删了磁盘上的
   `account.json`/`front.json`，没有清内存里的 `b.accountJSON`；下一次
   `LoadOrRegisterAccount` 看到 `accountJSON` 非空就直接复用旧凭据、不读盘不注册。
   只有进程重启、新 backend 的 `accountJSON` 为空才会真正重新注册。另外
   `masque.json` / `masque-outer.json` / `outer.json` 与内存里的
   `masqueAcct` / `outerAcct` 也没动。
2. **mihomo 的 Stop 不关闭旧出站**：`executor.Shutdown()` 只关 tun listener，
   `tunnel.UpdateProxies` 只是替换 map；旧 WG/OpenVPN 出站靠 GC finalizer 才
   `Close()`。旧 WG 设备与旧 UDP socket 会一直活到下一次 GC，甚至和新内核的
   `warp-base` 同类同私钥并存，互相抢握手。原生 WARP+OpenVPN 模式下
   `subPorts` 恒为 nil，`warpBackend.Close()` 旧判据根本不调用 `subout.Stop()`，
   只能靠 Kotlin `closeTun()` → `stopSubExit()` 兜底。

## 修复

### P0-1 账号重置真正生效

- 重置时清 `b.accountJSON`、`accountFailStreak`、`activeExitName`、本轮失败记账；
- 同步删除 `account.json` / `front.json` / `masque.json` / `masque-outer.json` /
  `outer.json`（`front.json` 走 `warp.ResetFrontAccount`）；
- 清进程级临时状态（`warp.ResetLocalSessionState`）：`masqueAcct` / `outerAcct` /
  `outer` / `masqueNest` / `metaAddr` / `pingAddr` / `lastGoodUnderlay` /
  `lastFastProtoFail` / `probeSpeedIP` / `ovpnLocalAddr` / `lastMasquePinFail` /
  扫描接口与源地址；
- 清端点复用缓存（`last-endpoint.json` / `endpoint-pool.json` 及其内存副本）；
- 快照新增 `accountReset`（本次失败是否触发重置）与 `accountResetCount`
  （本进程累计次数）；
- 日志：`WARP 账号已重置（清除旧设备凭据），下次连接将重新注册`。

不动用户设置、App 的节点速度记忆、订阅缓存与 `ovpnFailed` / `ovpnAuthFailed` /
`ovpnSilent` 的 TTL 记忆。

### P0-2 Stop 真正关闭旧内核

- `subout.Stop()` 在 `executor.Shutdown()` 之后遍历当前配置的 proxies（`C.Proxy`
  内嵌 `Close() error`）并发 `Close()`，**2 秒有界等待**；重复 Stop 幂等
  （出站自身 `sync.Once`，`running=false` 后直接返回）；Stop 全程持 `subout.mu`，
  与 `Start`（即 ApplyConfig）互斥；
- 不调用 `runtime.GC()`，不依赖 finalizer 做业务回收；
- `warpBackend.Close()` 对原生 WARP+OpenVPN 模式不再以 `subPorts != nil` 为条件：
  只要本次会话存在或出口类型为 openvpn/psiphon，就调用 `subout.Stop()`；
  同时清 `activeExitName`；
- 本地会话失效复位时清 `activeExitName`、本轮预热记账、warp 包级临时状态与端点
  复用缓存。`frontWatch` / `openvpnWatch` 本来就是每次连接新建，无需跨会话清。

### P0-3 App 的一次 reset retry

- 快照识别 `accountReset` 后，`WarpVpnService.connectLoop` 给同一轮连接一次免名额
  尝试：退回本次 `attempts`、清空 `tried`，日志
  `WARP 账号已重置，允许一次新的连接尝试`；`resetRetryUsed` 保证每次点击只给一次；
- 仍然失败才走原有 3 节点上限与 `teardownAfterFailure`；
- 用户任何时候点断开都仍走 `idle/stopping` 分支立即取消。

### P1 本地会话错误统一分类

新增纯函数（`engine/local_session_failure.go`）：

- `use of closed network connection` → 本地会话失效；
- `network is unreachable` → 本地会话失效；
- `operation not permitted` **且同窗口出现过上面任一证据** → 本地会话失效；
- 孤立的 `operation not permitted` → “未判定”：不记节点失败记忆、不计账号
  streak，但**不免** App 的节点名额（可能是系统 VPN 权限问题）。

命中后的行为：

- 不写 `ovpnFailed`、不 `forgetVerifiedEndpoint` / `forgetEndpointIf`、不计
  `accountFailStreak`；
- `Engine.Connect` 复位旧会话/端点缓存并关闭旧后端，日志
  `旧会话失效（本地 socket/网络不可达），正在重建`，快照带
  `localSessionFailure`；
- App 据此关旧 tun、重建系统 VPN 后重试，且不消耗 3 节点名额；自动重建次数
  有上限（`LOCAL_FAILURE_MAX_RETRIES = 2`），超过后回到正常节点失败路径；
- 预热满窗、排名/复核、探测分类（新增 `probeKindLocal`）共用同一判据；验证到
  本地失效证据时提前放弃本轮预热，不再逐个等满 11s/20s；
- 纯 WARP 失败路径不再因本地故障删掉上次成功端点。

### P1 单次高延迟 + 中继全无握手归因

- 不改 `frontLaggyVerdict`（`slowStreak ≥ 2`）与 `rawFlaps` 门限；
- 新增独立判据 `frontSpikeVerdict`：单次成功心跳 ≥1000ms；
- 汇总判据 `frontJitterVerdict`：原 `laggyNow` / `rawFlaps` 任一成立，或
  （单次 ≥1000ms 且本轮所有中继都没有 `handshake complete`）；
- 命中后沿用“换前置端点 + `undoWarmupRoundMarks` 撤销本轮失败记忆”。

### 保留不动

- 分应用 proxy 下“本进程 socket 不在隧道内 → selfcheck 跳过”（实时路由探测，
  在写 verdict 之前返回）；
- 短窗 11s 不记失败记忆、mixed-port 复核、3 节点上限、O-stop 分类文案、
  内核代际诊断与单“内核”前缀。

## 测试

新增/覆盖：

- `TestResetWARPAccountClearsMemoryAndCredentials`：清 `accountJSON`、凭据文件、
  端点缓存；重置后 `LoadOrRegisterAccount` 不再复用旧账号；
- `TestResetLocalSessionStateClearsGlobals`：包级会话状态全部清空；
- `TestStopClosesOldProxiesAndIsIdempotent` / `TestStopHoldsLockWhileClosingProxies`
  / `TestCloseProxiesBoundedTimesOut`：Stop 关闭旧 proxies、重复 Stop 幂等、
  与 Start/ApplyConfig 互斥、有界等待；
- `TestCloseStopsKernelForNativeWARPOpenVPN` / `TestCloseWithoutSessionDoesNotStopKernel`；
- `TestIsLocalSessionFailure` / `TestLocalSessionFailureVerdict` /
  `TestNodeFailureAllowedAndAccountBlocker` / `TestProbeKindClassifiesLocalFailures`；
- `TestEngineLocalSessionFailureSnapshotAndReset` / `TestEngineAccountResetSignal` /
  `TestEngineIsolatedPermissionErrorIsAmbiguous`：快照信号、复位日志、孤立 EPERM
  不免名额；
- `TestFrontSpikeVerdict` / `TestFrontWatchSpike` / `TestFrontJitterVerdict` /
  `TestOpenVPNWatchAnyHandshakeComplete`；
- `TestAppAccountResetRetryAndLocalRetryWiring`：App 侧 resetRetry 单次、名额
  退回与字段解析接线；
- `TestSelfcheckSkipLogicUnchanged`：selfcheck 跳过逻辑必须在探测之前。

CI 使用全量 `go test ./...`（以及 `-race`、`go vet ./...`），新增用例无需登记。

## 真机复测重点

1. 系统划掉 App（O-stop）后重新打开直接连接，不重启进程也能成功；
2. 锁屏断网恢复、飞行模式开关后连接可恢复；
3. 日志出现“WARP 账号已重置（清除旧设备凭据），下次连接将重新注册”
   “旧会话失效（本地 socket/网络不可达），正在重建”
   “WARP 账号已重置，允许一次新的连接尝试”，不再出现同进程 `try 11` 循环；
4. 本地会话错误不消耗 3 节点名额；重置后不会被上限立刻关停；
5. 常规连接/切换/断开回归正常；留意单次高延迟归因是否带来过多无效换端点。

## 真机复测总结（2026-12-23，通过）

0.2.226 真机复测通过，无阻塞项：

1. **系统划掉 App（O-stop）后重开连接**：O-stop 分类正确（被用户/系统停止，
   不是崩溃）；重开后直接连接成功；无同进程 `try 11` 循环，不再出现“必须重启
   App 才能连上”。
2. **显式关闭旧出站**：每轮失败/重建均出现 `[内核] 已显式关闭旧出站 13/14 个`；
   `WG Device closing/closed` 同步执行，不再靠 GC finalizer 兜底。
3. **本地会话失效重建**：出现 `旧会话失效（本地 socket/网络不可达），正在重建`
   与 `本地会话失效，重建系统 VPN 后重试（第 1/2 次）`；重建后用同一中继成功连接。
4. **3 节点上限与干净退出**：3 个节点全失败后
   `本次已试 3 个节点都没成功…关闭系统 VPN（失败不留残留）` → `stopping -> idle`
   → 正常退出，无残留系统 VPN。
5. **只用 WARP**：连接成功；`cdn-cgi/trace` 确认 `warp=on`、出口 `104.28.222.64`
   （AS13335 Cloudflare）。UI 显示的本地 CN IP 是分应用 proxy 下本进程 socket
   被排除的探测偏差，不是隧道故障。
6. **中间断网后同进程自动恢复**：日志出现大量 `network is unreachable` /
   `use of closed network connection`；未崩溃、未要求重启；最终经自动重连在第 3 个
   节点恢复成功。
7. **既有正确行为未回退**：单“内核”前缀与代际日志；短窗 11s 不记失败记忆；
   8s 排名测速；mixed-port 复核；自检 429/HTTP 失败处理；3 节点上限。

待 0.2.227 跟进（不阻塞 0.2.226 发布）：

- 已连接后断网的本地失效快速分类（当前仍走“出口长时间无数据，自动重连”，
  消耗 3 个节点、约 185s）；
- Stop 阶段产生的 closed 错误不应触发“本地失效重建”；
- rawFlaps=1 且已自愈后第 1 次探测超时的早退策略复核；
- 分应用 proxy 下出口 IP 探测走 mixed-port / 隧道内 socket；
- `198.18.0.2:53` fake-ip DNS hijack 无应答边角继续观察；
- `selfcheckStillOn` 会话代数 / `ovpnLocalAddr` 边界测试；
- 断网恢复过渡期中继大面积超时的等待 / 少量探测策略。

## 维护者说明（不进用户更新日志）

- 版本：versionName `0.2.226`、versionCode `229`。
- 回滚基线保持 `v0.2.222`；不动 `v0.2.225` 的 tag/Release。
- 真机复测通过后手动打 tag `v0.2.226` 并发布 APK（2026-12-23）。
- 已知取舍：孤立 `operation not permitted` 只按“未判定”处理，不免节点名额；
  本地会话失效自动重建最多 2 次；账号重置免名额重试每次点击最多 1 次。
- 后续（P2）：`selfcheckStillOn` 增加会话代数，避免同端点原地复位后旧自检
  goroutine 给新会话写结论；`ovpnLocalAddr` 复位后误跳过的边界用例。

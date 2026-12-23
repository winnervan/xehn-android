# 0.2.227 — 已连接断网快速重建与恢复过渡期收敛

0.2.226 已发布（真机复测通过）。0.2.227 针对复测后的遗留观察项做最小修复。
回滚基线保持 `v0.2.222`，不动 `v0.2.225` / `v0.2.226` 的 tag/Release。

## 1. 已连接后断网：复用本地失效分类，快速重建

0.2.226 复测暴露：已连接后断网时仍走旧的“出口长时间无数据，自动重连”，
要等出口探测连续 3 次失败（≈45s，甚至 90s 零流量兜底），随后看门狗按普通节点
重连，消耗 3 个节点、约 185s 才恢复。

- 内核日志回调增加 `liveLocalFailure`：已连接会话期内见到
  `network is unreachable` 或 `use of closed network connection` 即置位；
  孤立 `operation not permitted` 不置位（歧义，避免误触发重建）。
- Engine `startStats` 每 2s 采样时 `ConsumeLiveLocalFailure()`（一次性），
  命中立即：
  - 日志 `已连接会话出现本地会话失效（旧 socket 已关闭 / 网络不可达），正在重建`；
  - 快照 `LocalSessionFailure=true`（配合 `NeedRecover`）；
  - `markNeedsRecover()`，不再等出口探测 3 次失败。
- 连接成功进入已连接态前 `ResetLiveLocalFailure()`，避免把连接阶段积累的
  瞬时日志误判为断线。
- App 看门狗：
  - 区分日志：本地失效走 `本地会话失效（旧 socket/网络不可达），自动重建（第 N 次）`，
    其余仍为 `出口长时间无数据，自动重连（第 N 次）`；
  - 本地失效重建前先等物理网络可用（`hasUsablePhysicalNetwork()`，最多 60s），
    再等 `LOCAL_RECOVER_SETTLE_MS = 2500ms`，避免断网刚恢复就批量判死中继；
  - 仍受既有 `RECOVER_MAX` 与用户随时断开的取消路径约束。

## 2. Stop 阶段错误归因隔离

0.2.226 日志里，中继全超时后 `subout.Stop()` 关闭旧 OpenVPN/WG 出站会打印
`OpenVPN link closed ... use of closed network connection`，被本地失效采集器
记下 → Engine 把这次正常的中继全灭误判成“旧会话失效，正在重建”。

- 新增 `localEvidenceArmed`：只有连接/已连接采集期才记录本地失效日志；
- 新增 `endLocalFailureWindow()` / `EndLocalFailureWindow()`，在所有主动停内核前
  调用：原生出口失败分支（`egress_native_warp_openvpn.go`，在 `subout.Stop()` 前）、
  `StartSubMode` 失败收尾、`StopSubExit`、`warpBackend.Close`、
  `Engine.SetSubExit(false)`；
- 新增单测：Stop 阶段的 closed 日志不产生本地失效证据；源码断言
  `endLocalFailureWindow` 必须排在 `subout.Stop()` 之前。

## 3. rawFlaps=1 且已自愈后不再早退

`probeWarpBaseDataPlane` 第 1 次探测超时原本取 `rawFlapsNow()`，只要 ≥1（哪怕
之后收到握手应答已自愈）就立即判“会话已断”，放弃剩余 2 次探测。

改为使用已销账口径 `flapsNow()`：已自愈时退回 0，仍会继续探测/走心跳判定；
`frontProbeVerdictOf` 的 `flaps > 0` 语义不变。新增单测覆盖
“重握手 1 次 → 收到应答自愈 → flaps=0/rawFlaps=1”以及源码断言。

## 4. 分应用 proxy 下出口 IP 探测

分应用 proxy（仅代理所选应用）把本进程排除出 VPN 时，宿主栈普通 socket 走物理
网卡，`fetchExitMeta` 直连查回本机公网 IP，UI 就把本地 CN IP 显示成出口。

新增 `exitMetaProxyPort` 纯函数并接入 `Engine.fetchExitMeta`：

- 有内核 mixed-port（native WARP+OpenVPN / 订阅）→ 走 mixed-port；
- 原生 OpenVPN 但拿不到 mixed-port → 跳过（保留原有保护）；
- 其它模式且 `HostStackProbeInTunnel()==false` → 跳过，并日志说明“本进程 socket
  不在隧道内（分应用排除自身），直连查回来的是本机 IP，不能当出口”；
- socket 确实在隧道内 → 仍允许直连查询（proxyPort=0）。

## 5. fake-ip DNS hijack 观察项

`198.18.0.2:53` 已在 `hijackAddrs()` 中包含（`tunSelfDNS+":53"`），并有
`TestDNSHijackCoversTunSelfAddress` 等回归保护；本轮日志两次 DNS 自诊均为
`198.18.0.2:53→fake-ip / 2ms`、判读“DNS 这条链正常”。确认不影响网页解析，
本版不改代码，继续观察。

## 6. selfcheck 会话代数 + ovpnLocalAddr 边界

- `session` 增加 `connGen`：每次进入 `StateConnected` +1；`runSelfcheck` 启动时
  捕获代数，`selfcheckStillOn(endpoint, gen)` 同时校验状态、端点与代数；同端点
  原地复位后旧 goroutine 不再给新会话写结论。
- 新增 `TestSelfcheckStillOnRejectsOldSessionGeneration`、
  `TestOVPNLocalAddrResetBoundary`（复位后 `openVPNLocalAddrNow()` 必须为 false，
  非法地址被拒绝）。

## 7. 断网恢复过渡期中继超时

- 新增 `localRecoveryGrace = 30s`：每次本地会话失效复位记录时间；
- 过渡期内 `nodeFailureAllowed` 返回 false，预热满窗失败也不写节点失败记忆，
  日志 `OpenVPN 出口：本地故障恢复过渡期（30s 内），<node> 的预热失败暂不记节点失败记忆`；
- 过渡期过后恢复正常记账；配合 App 侧的网络等待 + 2.5s 稳定等待。
- 单测覆盖过渡期内不记、过渡期后恢复记账，以及预热路径接线断言。

## 测试

新增/更新单测：

- `TestLiveLocalFailureConsumedOnce` / `TestConnectedLocalFailureWiring`；
- `TestStopPhaseClosedLinesIgnored` / `TestEgressFailureDisarmsEvidenceBeforeStop`；
- `TestProbeEarlyExitUsesSettledFlaps`；
- `TestExitMetaProxyPort`；
- `TestSelfcheckStillOnRejectsOldSessionGeneration` / `TestOVPNLocalAddrResetBoundary`；
- `TestLocalRecoveryGraceSuppressesNodeMarks` / `TestRecoveryGraceWiring`；
- `TestAppConnectedLocalRecoverWiring`（App 看门狗接线源码断言）。

CI 全量 `go test ./...`、`go vet ./...`、`-race ./warp`、`-race . ./subout`。

## 真机复测重点

1. 已连接后断网：应出现
   `已连接会话出现本地会话失效（旧 socket 已关闭 / 网络不可达），正在重建`
   与 `本地会话失效（旧 socket/网络不可达），自动重建`，快速恢复，不消耗 3 个节点；
2. 断网恢复过程中先等待可用物理网络并稳定 2.5s，再重建；
3. 中继全超时后 Stop 阶段的 closed 日志不再出现“旧会话失效，正在重建”；
4. 分应用 proxy 下 UI 出口 IP 不再显示本地 CN IP（无内核代理时跳过查询）；
5. rawFlaps=1 自愈后第 1 次探测超时应继续剩余探测，不再立即判会话已断；
6. 常规连接/断开/重连回归正常；DNS 解析正常。

## 真机复测总结（2026-12-23，通过）

0.2.227 分应用 proxy + 中间断网复测通过，无阻塞项：

1. **分应用 proxy 下 UI 出口 IP 正常**：开启分应用 proxy（24 个应用，模式
   proxy）时日志出现 `分应用已生效：24 个应用（模式 proxy）`、
   `本进程的 socket 不进隧道（排除自身/分流未覆盖）…`、`selfcheck 跳过：本进程的
   socket 不在隧道内（排除自身）…`；出口 IP 经 mixed-port 补全为
   `130.62.148.8 (JP) · Internet Multifeed CO. · AS55392 · 商网`，重建轮为
   `126.2.62.167 (JP) · SOFTBANK Corp · AS17676 · 家宽`，不再显示本地 CN IP，
   selfcheck 跳过且不误报 `tunnel_unreachable`。
2. **已连接后断网快速识别本地失效**：断网时立即出现
   `[engine] 已连接会话出现本地会话失效（旧 socket 已关闭 / 网络不可达），正在重建`
   与 `[vpn] 本地会话失效（旧 socket/网络不可达），自动重建（第 1 次）`，不再走旧的
   “出口长时间无数据，自动重连”消耗 3 个节点；随后 `connected -> stopping`、
   `内核第 6 代停止`、`断开后 fd=211 goroutines=26`、`stopping -> idle`。
3. **无物理网络时等待**：出现 `当前没有可用物理网络，等待网络恢复后再重建`，
   不再盲试节点。
4. **网络恢复后重建成功**：WARP 端点 `8.6.112.110` 上游 252 KB/s 低于 781 地板
   自动换 `8.6.112.214`（1240 KB/s 达标）；第 7 代内核应用成功，3 条中继预热并
   测速 `jp-121.113.6.228-1966 ≈769 KB/s`、`jp-126.2.62.167-1335 ≈986 KB/s`、
   `jp-130.62.148.8-56071 ≈436 KB/s`；选定 `jp-126.2.62.167-1335`，出口实测
   ≈508 KB/s，出口 IP 补全为 `126.2.62.167 (JP)`，恢复 `connected`，无需重启。
   重建后第 1 个节点即成功，3 节点上限未触发。
5. **Stop 阶段归因隔离**：本轮断网在连接阶段本身命中本地失效（符合预期），
   Stop 阶段的 closed 日志未再误触发“旧会话失效，正在重建”。
6. **保留项未回退**：单“内核”前缀、代际日志（第 6/7 代）、`[protect]` 本轮/累计/
   分类、8s 排名测速、短窗 11s 不记失败记忆、mixed-port 复核、备选出口空闲超时
   不记失败记忆、显式关闭旧出站 13/14 个均正常。

观察项（不阻塞 0.2.227，记入 0.2.228）：

- `已连接会话出现本地会话失效（旧 socket 已关闭 / 网络不可达），正在重建`
  连续输出两次 —— 多个路径同时命中本地失效判据、未做去重；功能正确，仅日志重复；
- 断网恢复过渡期中继大面积超时的等待策略（上一份 0.2.227 日志：88.6s 的恢复
  尝试超过 30s `localRecoveryGrace`，4 个候选仍被写进失败记忆）；
- `selfcheckStillOn` 会话代数 / `ovpnLocalAddr` 边界测试已补，继续由单测覆盖；
- 其他未命中失败路径补真机或明确单测覆盖说明。

## 维护者说明（不进用户更新日志）

- 版本：versionName `0.2.227`、versionCode `230`。
- 回滚基线保持 `v0.2.222`；不动 `v0.2.225` / `v0.2.226`。
- 真机复测通过后手动打 tag `v0.2.227` 并发布 APK（2026-12-23）。
- 每项修复各自一个 commit；第 5 项（fake-ip DNS 边角）确认现有保护足够，无代码改动。

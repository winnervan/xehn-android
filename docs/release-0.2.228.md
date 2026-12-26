# 0.2.228 — AUTH_FAILED 瞬态冷却收敛与首次恢复尝试过渡期

0.2.227 已发布（真机复测通过）；本版按 0.2.227 遗留观察项做最小修复。
回滚基线：`v0.2.227`；不动更早的 tag/Release（`v0.2.222` / `v0.2.225` / `v0.2.226` 保留但不再作为当前基线）。

## 1. AUTH_FAILED 瞬态拒绝不误冷却可用节点

0.2.225 把任意一次 AUTH_FAILED 都写成 10 分钟冷却，但真机取证（0.2.183）里
AUTH_FAILED 的根因是**同源并发登录**（并行预热 + 混合复核），不是节点凭据坏。
并行预热一上来就多条登录在途，这类拒绝无法归因到单个节点，写冷却等于误杀。

- 新增 `noteOpenVPNAuthFailure(id, parallelCandidates)`：
  - `parallelCandidates > 1`（并行预热 / 批量探测）：按瞬态处理，不写冷却、
    不计待复核次数，并清掉该节点之前的待复核计数；
  - `parallelCandidates == 1`（独占登录）：记一次待复核，连续 2 次
    （`openvpnAuthStrikeLimit`）才写 10 分钟冷却；
  - 任何成功（探测成功 / 连接成功）仍走 `clearOpenVPNAuthFailed`，同时清掉
    冷却与待复核计数。
- 预热路径（`verifyNativeOpenVPNEgress`）与批量探测路径（`TestOpenVPNNodes`）
  都改为按本轮候选数走上述判据；并发轮拒绝落日志
  `按瞬态处理不写冷却`，独占登录凑满两次落
  `独占登录连续 2 次凭据被拒，写入 10m0s 冷却`。
- 冷却仍只把候选垫到最后，不删除候选，不写 `ovpnFailed`，不参与抖动轮撤销。

## 2. 已连接本地会话失效日志去重

0.2.227 真机上「已连接会话出现本地会话失效…正在重建」连续输出两次：同一故障
会连续打出多行 closed / network unreachable，`ConsumeLiveLocalFailure` 消费后
下一行又把 `liveLocalFailure` 置位，而会话还没切走。

- 新增 `liveLocalFailureReported`：本次已连接会话的 live 标记被消费后，后续同类
  日志不再重新置位；
- `ResetLiveLocalFailure`（连接成功进入已连接态前）、`beginLocalFailureWindow`、
  `ResetAfterLocalSessionFailure` 复位该标记，新会话重新武装；
- 新增单测断言：首次消费后同故障多行日志不再触发；复位后新会话可再次触发。

## 3. 断网恢复过渡期覆盖首次恢复尝试且不耗名额

0.2.227 日志里恢复尝试持续 88.6s，超过固定 30s 的 `localRecoveryGrace`，
4 个候选仍在后半段被写进失败记忆。

- 新增 `recoveryAttemptPending` / `recoveryAttemptActive`：
  - `ResetAfterLocalSessionFailure` 置 pending；
  - 已连接会话健康监护命中本地失效时调用 `ArmRecoveryAttempt` 置 pending
    （这条路径不经过 Connect 失败复位，不布防则过渡期不生效）；
  - `beginConnectAttempt` 消费一次 pending 转为 active（仅复位后首次 Connect）；
  - `inLocalRecoveryGrace` 在 active 期间恒为 true（覆盖整次尝试），
    固定 30s 窗口仍保留；
  - `Connect` 返回时清 active，过渡期随之收口。
- App 侧：看门狗本地失效重建的 Intent 带 `EXTRA_LOCAL_RECOVERY`，连接循环
  `recoveryFreePending` 只对首次恢复尝试生效：失败时 `attempts--` 不占 3 节点
  名额，并落日志 `本地失效恢复过渡期：首次恢复尝试失败不占节点名额`；
  与账号重置免名额同时命中时不重复退回。

## 4. selfcheck 会话代数 / ovpnLocalAddr 边界回归

- `TestSelfcheckStillOnRejectsOldSessionGeneration`：验证同端点原地复位后
  旧 selfcheck goroutine 不能给新会话下结论，新会话自己的自检通过。
- `TestOVPNLocalAddrResetBoundary`（warp 包）：复位后 `openVPNLocalAddrNow()`
  必须返回 false，非法地址被拒绝。
- 两项均由单测覆盖，本轮无代码改动。

## 5. 未命中失败路径的覆盖说明

本版新增路径在真机复测前先由单测/源码断言覆盖，真机复测重点见下：

- AUTH_FAILED 并发瞬态、独占首次待复核、连续两次冷却、成功后清计数：
  `TestAuthFailedTransientNotCooled`；真机侧观察
  `按瞬态处理不写冷却` / `独占登录连续 2 次凭据被拒，写入 10m0s 冷却` 是否出现。
- 本地失效日志去重：`TestLiveLocalFailureConsumedOnce` 追加断言；真机观察
  「正在重建」每轮恢复只出现一次。
- 恢复过渡期覆盖首次尝试：`TestRecoveryGraceCoversFirstAttempt`；真机观察
  88s 级恢复尝试的后半段是否出现 `本地故障恢复过渡期…暂不记节点失败记忆`。
- App 首次恢复尝试免名额：`TestAppLocalRecoveryFreeAttemptWiring`（源码断言）；
  真机观察 `首次恢复尝试失败不占节点名额` 且 `本次第 N/3 个` 计数不提前到 3。

## 测试

- 新增/更新：
  `TestAuthFailedTransientNotCooled`、
  `TestLiveLocalFailureConsumedOnce`（追加）、
  `TestRecoveryGraceCoversFirstAttempt`、
  `TestArmRecoveryAttemptFromConnectedMonitor`、
  `TestAppLocalRecoveryFreeAttemptWiring`；
- 本机执行 `go test ./...`、`go vet ./...` 全绿；`-race` 由 CI 执行
  （本机 proot 内核 TSan 报 `unsupported VMA range`，无法本地运行）。

## 真机复测重点

1. 常规连接/断开/重连回归正常；
2. 出现 AUTH_FAILED 时，若本轮为并行预热/批量探测，日志写「按瞬态处理不写冷却」，
   不出现该节点进入冷却垫后的提示；独占登录第二次被拒才出现冷却；
3. 已连接断网重建时，「已连接会话出现本地会话失效…正在重建」只出现一次；
4. 长时间恢复尝试中，后半段预热失败仍提示恢复过渡期、不写节点失败记忆，
   App 侧首次恢复失败不消耗 3 节点名额；
5. 无物理网络等待、网络恢复后重建成功等 0.2.227 行为保持正常。

## 真机日志分析（2026-12-25，部分）

日志来自 `0.2.228(231)`（对应版本升号提交 `78815fe` 的构建；其后补丁见下）。
只取出现 `[app] UI 启动 0.2.228(231)` 之后的段作为本版验收证据：

- 常规连接/退出：3 次连接成功（27.6s、33.5s、断网恢复 15.6s），出口 IP 均补全；
  正常退出时 mihomo 关闭旧出站 14 个、内核代次与 fd 回收正常，无残留系统 VPN。
- 本地失效日志去重：断网时连续多行
  `connection closed ... use of closed network connection` /
  `network is unreachable` 之后，`[engine] 已连接会话出现本地会话失效…正在重建`
  只出现 1 次（旧版本段同一类场景也各只 1 次），去重生效。
- AUTH_FAILED：0.2.228 段内未出现 AUTH_FAILED；`按瞬态处理不写冷却` /
  `独占登录连续 2 次凭据被拒` 未命中，AUTH_FAILED 两条路径仍需真机复测确认。
- 恢复过渡期：0.2.228 段内断网恢复首次尝试 15.6s 即成功，未命中
  `本地故障恢复过渡期…暂不记节点失败记忆` 与 `首次恢复尝试失败不占节点名额`。
- 复核发现缺口：已连接断网（健康监护命中）不经过 Connect 失败时的
  `ResetAfterLocalSessionFailure`，原实现没有为下一次 Connect 布防首次恢复
  尝试，过渡期在这条主路径上不会生效。已在后续提交补 `ArmRecoveryAttempt`
  （健康监护命中时置 pending），需用新构建复测长恢复尝试。
- 日志前段（0.2.228 启动前）出现过一次 200s 连接无结果强制收尾 + WARP 前置
  60s 无可用端点，属于旧构建/物理网络未恢复场景，不计入本版验收；其后的
  `首次恢复尝试失败不占名额` 路径仍待新构建覆盖。

## 真机日志分析（第二轮，2026-12-25，首次启动场景）

第二轮日志为清理数据后的首次启动（`第一次启动：正在注册本机 WARP 账号`，
节点列表刷新 130 个，0.2.228(231)）：

- WARP 前置正常（端点握手成功、实测 1252/1587/1954 KB/s，数据面通）；
- 3 次连接尝试各试 5 个 OpenVPN 中继，共 15 个节点全部 20s/11s 窗口 Timeout，
  本轮无任何 AUTH_FAILED、无凭据相关日志；
- 短窗正确：第二/三次轮次对 11s 短窗超时的节点不记失败记忆（日志
  `只在 11s 的短窗里超时（不是满窗），不记失败记忆`），失败记忆把 4 个节点垫后；
- 第 3 次仍失败后按 3 节点上限收尾：`本次已试 3 个节点都没成功` →
  `关闭系统 VPN（失败不留残留）` → `正常退出`，无残留；
- 本轮没有本地会话失效、没有 `正在重建`、没有恢复过渡期，也没有 AUTH_FAILED；
  0.2.228 第 1–3 项新增路径仍未命中，属「失败全在中继 Timeout」的常规失败场景。

## 真机日志分析（第三轮，2026-12-26，断网恢复长尝试）

本轮日志覆盖两次已连接断网重建，验收结果：

- 本地失效日志去重：两次断网各出现大量 `network is unreachable` /
  `use of closed network connection` 行，`[engine] 已连接会话出现本地会话失效…正在重建`
  每次只出现 1 行（全局共 2 行、对应 2 次恢复），去重生效；
- 断网后看门狗先等待物理网络（`当前没有可用物理网络，等待网络恢复后再重建`）再重建；
- 恢复过渡期覆盖首次恢复尝试全程：两次恢复尝试分别耗时 47.3s、41.7s（都超过
  固定 30s），后段失败仍命中
  `本地故障恢复过渡期（…），<node> 的预热失败暂不记节点失败记忆`，
  不再出现 11s 短窗失败记忆；
- 两次恢复均首次尝试成功（出口 IP 补全、selfcheck verdict=ok），
  因此 `首次恢复尝试失败不占节点名额` 未命中；AUTH_FAILED 仍为 0，
  这两条继续待真机日志覆盖；
- 日志同时暴露文案问题：长尝试后段仍写「30s 内」与实际不符，已把文案改为
  `复位后 30s 内或首次恢复尝试进行中`（仅日志文案，行为不变）。

## 真机日志分析（第四轮，2026-12-26，恢复失败免名额与 AUTH_FAILED 并发）

本轮安装的是含 `ArmRecoveryAttempt` 与过渡期新文案的 0.2.228(231) 构建（日志已出现
`复位后 30s 内或首次恢复尝试进行中`）：

- 前 3 次节点尝试：1/3 101.9s 失败（WARP 前置正常、Zas 出口数据面不转发）、
  2/3 44.7s 失败（中继全 Timeout）、3/3 36.0s 成功；
- 3/3 的并行预热期间出现 1 次
  `[出口] 第 1 次凭据被拒（AUTH_FAILED）：这条路线上的候选此刻登录不上`，
  同一轮 3 条候选照常预热通过并选中 `jp-126.23.195.153-1405`，连接成功；
  该 AUTH_FAILED 由 mihomo 日志计数（无出口归属）暴露、未写节点冷却，
  也没有把可用候选垫后 —— 并发瞬态不误冷却的行为符合预期；
  显式的 `按瞬态处理不写冷却` / `独占登录连续 2 次凭据被拒，写入…冷却`
  两条日志仍未在真机出现，继续由单测覆盖；
- 已连接断网：`已连接会话出现本地会话失效…正在重建` 只出现 1 次（去重）；
  随后恢复尝试 33.5s 因本地会话失效失败；
- 首次恢复失败免名额（命中）：出现
  `本地失效恢复过渡期：首次恢复尝试失败不占节点名额` 与
  `本地会话失效，重建系统 VPN 后重试（第 1/2 次）`，App 用同一中继重建 tun 后
  `本次第 1/3 个` 重新计数（名额已退回）；
- 重试尝试 47.0s 成功，后段预热失败仍按恢复过渡期不记失败记忆；
- 之后 UI 重启再次连接 34.9s 成功、出口 IP 补全。

## 验收结论（2026-12-26）

| 验收点 | 结果 |
|---|---|
| 常规连接：前 2 次节点失败（101.9s / 44.7s）、第 3 次成功（36.0s） | 通过 |
| AUTH_FAILED 并发瞬态：出现 1 次，3 条候选仍预热通过、无冷却/垫后 | 通过 |
| 首次恢复失败免名额：`正在重建` 仅 1 次；33.5s 失败后出现「首次恢复尝试失败不占节点名额」+「重建系统 VPN 后重试（第 1/2 次）」，下次回到「本次第 1/3 个」 | 通过 |
| 恢复过渡期覆盖：47.0s / 41.7s 超过 30s 的尝试中，后段预热失败仍按过渡期不写失败记忆 | 通过 |
| 独占登录连续两次 AUTH_FAILED 写入冷却 | 真机未命中；由单测（`TestAuthFailedTransientNotCooled` 等）覆盖，不阻塞发布 |

结论：0.2.228 四项验收点已真机通过，允许打 tag `v0.2.228` 并发布。

## 维护者说明（不进用户更新日志）

- 版本：versionName `0.2.228`、versionCode `231`。
- 回滚基线：`v0.2.227`；不动 `v0.2.222` / `v0.2.225` / `v0.2.226` 的 tag/Release。
- 真机复测通过后手动打 tag `v0.2.228` 并发布 APK（2026-12-26）。
- 每项修复各自一个 commit；第 4 项仅回归确认，无代码改动。

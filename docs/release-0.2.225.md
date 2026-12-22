# 0.2.225 — AUTH_FAILED 独立归因与冷启动日志收敛

0.2.224 正式版已发布（回滚基线 `v0.2.222`）。本版按 0.2.225 待办推进，
不改 0.2.224 的 tag/Release。

## AUTH_FAILED 单独归因

- 批量探测的失败分桶新增独立 `AUTH_FAILED` 计数，既有分桶文案与语义保持不变：
  `失败分桶：节点无响应 N（0 次重传）· 未判定-超时 M · 前置未接通 L · AUTH_FAILED K`
- 连接阶段最终错误串在本轮出现 AUTH_FAILED 时追加：
  `（含 N 条 AUTH_FAILED：节点凭据被拒）`；保留 `%w` 错误链，`errors.Is` 仍成立。
- 新增独立的 `ovpnAuthFailed` 冷却（10 分钟）：
  - 与 `ovpnFailed`（网络失败记忆）完全分开，不写入网络失败记忆；
  - 不参与 `undoWarmupRoundMarks`（抖动轮只撤网络失败，不撤凭据失败）；
  - 仅把冷却中的候选垫到候选末尾，不删除候选；
  - 成功连接/探测成功清掉该节点的凭据冷却。
- 探测阶段出现 AUTH_FAILED 不再调用 `markOpenVPNFailed`。

## 日志噪声折叠

- `VpnLog.isMihomoDetail` 默认折叠以下 mihomo 明细（`mihomoVerbose` 打开仍可看）：
  - `dns resolve failed` + `couldn't find ip`（无 IPv6 环境下 `ipv6.icanhazip.com`
    的预期探针失败）；
  - `ipv6.` + `couldn't find ip`；
  - 重复的 `openvpn authentication failed: AUTH_FAILED` 逐条行。
- 引擎侧 AUTH_FAILED 分桶与最终错误提示不受日志折叠影响。

## 内核生命周期诊断（仅日志）

- `subout.Start` 成功 `ApplyConfig` 后记录：`内核第 N 代已应用：goroutines=… fd=…`。
- `subout.Stop` 在 `executor.Shutdown()` 后记录：`内核第 N 代停止（旧 worker 待 GC 回收）：goroutines=… fd=…`。
- **不调用 `runtime.GC()`，不清空 proxies，不改生产生命周期**；显式回收评估另开实验。

## 测试改进

- 新增无真凭据的合成 `client.config` fixture，覆盖 `buildPsiphonConfigWithMode` 与
  `buildPsiphonConfigTactics`（含 tactics 禁用、协议族筛选、`LoadConfig` 接受性）；
  真凭据用例缺文件时仍保留 Skip。
- 抽出 `mixedPortFallbackEligible` 纯决策函数；`TestMixedPortFallbackAfterWipeout`
  改为行为表测试，原源码字符串断言保留为接线辅助守门。

## 真机复测重点

1. AUTH_FAILED 与超时混合时，批量探测分桶出现 `AUTH_FAILED N`，连接失败错误串带
   `（含 N 条 AUTH_FAILED：节点凭据被拒）`；
2. 含 AUTH_FAILED 的节点进入独立冷却，前置抖动后仍不被撤销（日志中冷却提示）；
3. 无 IPv6 环境下 `ipv6.icanhazip.com` 的 DNS 失败不再刷主日志；
4. 连接/断开时出现内核代际与 goroutine/fd 诊断行；断开后 goroutine/fd 的回收时序
   与旧代 GC 一致；
5. 常规连接、切换、退出回归正常。

## 已知验证说明（2026-12-22 真机日志）

- 已通过：生命周期诊断 Start/Stop、8s 排名测速与 TLS 超时分类、首次交接超时不早退、
  前置小结双口径 + slowStreak、IPv6 噪声折叠、AUTH_FAILED 计数与 mihomo 明细折叠、
  备选归属与常规回归。
- 该轮连接最终成功，AUTH_FAILED 的**批量探测分桶 / 最终错误串提示 / 冷却垫底日志**
  三条失败路径未命中（由单测覆盖）；待全灭或连接失败轮补一份真机日志确认。
- 已修：启动诊断曾打成「内核内核第 N 代已应用」（前缀重复），本版修正为
  「内核第 N 代已应用」。

## 真机复测结果（2026-12-23，通过）

- 启动/停止诊断均只出现一个「内核」：
  `[diag] 内核第 1–4 代已应用：goroutines=… fd=…`，
  `[diag] 内核第 1–4 代停止（旧 worker 待 GC 回收）：…`；未调用 `runtime.GC()`，
  未清空 proxies。
- IPv6 探针噪声已折叠：主日志未再出现 `ipv6.icanhazip.com … couldn't find ip`。
- 短窗不记失败记忆：多轮 `只在 11s 的短窗里超时（不是满窗），不记失败记忆` 正常。
- mixed-port 复核与 3 节点上限：全灭后走 `并行预热全灭：改用 mixed-port 串行复核一次`；
  复核未救起后正确失败换节点；第 3 个节点失败后
  `本次已试 3 个节点都没成功…关闭系统 VPN（失败不留残留）` → `error -> stopping ->
  stopping -> idle` → `正常退出`，无残留系统 VPN，断开后无旧 mihomo/WG 刷屏。
- 常规回归：KR 节点 `kr-14.35.112.79-1385` 连接成功（出口 IP 补全、测速 4297 KB/s、
  `verdict=ok`）；MTU 文案与双口径前置小结正常；断开干净。
- 本轮无 AUTH_FAILED（失败均为 Timeout / 短窗 11s / delay test），因此批量分桶
  `AUTH_FAILED K`、最终错误串 `（含 N 条 AUTH_FAILED：节点凭据被拒）` 与冷却垫底日志
  未在真机命中；三条失败路径由单元测试覆盖（分桶、错误链、冷却不被抖动轮撤销），
  不阻塞本版发布。

## 维护者说明（不进用户更新日志）

- 0.2.225 每项单独 commit；版本 `0.2.225` / versionCode `228`。
- 回滚基线保持 `v0.2.222`；不动 `v0.2.224` 的 tag/Release。
- 未在本版做旧 mihomo worker 的显式 GC/清空 proxies（仅诊断日志），后续若评估，
  需确保 idle 且有界等待，另开实验分支。

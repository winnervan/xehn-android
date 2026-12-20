# 0.2.223 — 连接更快、抖动不再一票定罪、protect 计数按轮增量

本版三块内容：连接耗时与出口选速（9c0c35b / 1de55dc）、前置抖动与 protect
的诊断口径（729afd4 / 0be70db / 628f2d3 / 5c63967），以及 CI 硬门禁与 race 覆盖
（d4a397d 之后的 CI 提交，见「维护者说明」）。

## 一、连接耗时与出口选速

- **历史端点优先**：`engine/warp/session.go` 的 `candidates()` 把 `Prefer`（上次
  成功的端点）与 `PreferList` 固定排在最前，其余候选有 `KnownBps` 记录时按实测
  速度降序排；已有历史记录时**不再做 15 秒的 fd 预扫描**（那段预算现在直接用来
  握手）。已验证端点从 8 条放宽到 24 条。
- **前置握手超时 20s → 4s**：4s 没完成握手就换下一个端点，日志写明
  「握手没完成（预算 4s），换下一个端点」。
- **候选等齐再排名**：第一条候选预热通过后，3 秒收集窗只用于报进度，
  不再到点就按已有成绩收尾；等剩余候选都出结果（或到数量/总预算上限）后，
  统一按实测速度排序。去掉了「没快 1.5 倍就用第一条」的门槛 —— 速度差 1.0–1.4
  倍当噪声的旧假设，会让一条其实更快的备选永远轮不到。
- **慢节点只退一次**：VpnGate 出口低于地板时，不再要求「有实测明显更快」的
  证据才换，只要还有没试过的同档或更好候选就换，直到 `OPENVPN_MAX_TRIES` 或
  候选耗尽；不降级（家宽不换机房）；如果上一个节点明显更好，退回它且只退一次；
  用户钉死的节点保持不动。

## 二、前置重握手计数区分「已销账」与「会话累计」

`engine/front_watch.go` 新增只增不减的 `rawFlaps`（会话累计），`flaps` 仍可被
自愈回退（已销账）：

- 自愈只回退 `flaps`；`rawFlaps` 用于 flood、摘端点、`frontSessionDead`；
- `resetSessionLocked` 同时清零两者（换端点 = 换会话）；
- observe 日志同时报两个数，读日志不会再拿「已销账」的量判「本轮失败」。

守门用例：`TestFrontSessionDeadUsesRawFlapsAfterSelfHeal`。

## 三、前置抖动判据窗口化

`frontLaggyVerdict` 从「`ok>0 && maxMs>=500`」改为「`ok>0 && slowStreak>=2`」：

- `note` 记录连续慢/失败（失败与慢成功都累计，快成功清零，换端点清零）；
- 单次 1142ms 这类尖峰不再一票终身，也不会在下一轮撤销中继失败记忆；
- 中继全灭归因增加 `rawFlaps` 交叉，日志区分「连续慢/失败 N 次」与
  「内核累计重握手 N 次」。

## 四、protect 按轮增量与地址分类（纯观测）

- `engine/warp/protect.go`：新增地址分类（按类计数、最近失败地址、快照与测试重置）；
- `[protect]` 输出「本轮成功/失败（分类 dial_target=…）；累计成功 A、失败 B」，
  累计 95 不再被当成每轮新增；
- 连接失败错误串在本轮有新增 protect 失败时附带提示，仍保留 `%w`
  （`errors.Is(err, errWarpBaseNoDataPlane)` 继续成立）；
- 不改 `ProtectControl` 签名，不改连接决策。

守门用例：`TestProtectDelta`、`TestFormatProtectClassDelta`、
`TestWithProtectFailureHint`、`TestClassifyProtectAddress`、
`TestProtectStatsSnapshotAndReset`（`engine/protect_hint_test.go`、`engine/warp/protect_test.go`）。

## 五、交接探测与 mixed-port 复核

- **交接探测兜底**：`probeWarpBaseDataPlane` 在 `rawFlaps>=3` 时不再宣称
  「数据面已通」，返回 `errWarpBaseNoDataPlane` 走有界换端点；
- **mixed-port 复核只看待复核出口**：`repeatHandshake` 收窄到 `evidencedExit` /
  当前在用出口，备选出口在后台重握手不再误杀复核；`repeatHandshakeExits`
  最多返回一条，日志不再写「各 ≥2 次」；`passed` 非空但数据面确认失败时，
  不再误报「并行预热全灭」。

守门用例：`TestFrontProbeRawFlapsBlocksReady`、`TestRepeatHandshakeScopedToEvidencedExit`。

## 六、诊断日志

- `[protect]`：本轮增量 + 地址分类 + 累计；
- `[front] 前置小结`：连续慢/失败时输出次数；
- `[front]` 重握手：区分已销账与会话累计。

## 真机冒烟核对（发版前必做）

1. `[front]` 小结出现「连续慢/失败 N 次」；
2. 中继全灭归因区分「连续慢/失败 N 次」与「内核累计重握手 N 次」，单次 1142ms
   尖峰后不再出现「前置抖动 → 换端点重来 / 撤销中继失败记忆」；
3. `[protect]` 显示「本轮成功/失败（分类 …）；累计成功 A、失败 B」，累计 95 不
   被当成新增；本轮有新增 protect 失败时错误串带提示，且 `errors.Is` 仍命中；
4. 交接瞬间 `rawFlaps>=3` 时不先打「数据面已通」，走有界换端点；
5. 选中/有证据出口反复重握手时才跳过 mixed-port 复核，备选出口后台重握手不误杀；
6. 连接成功、断开、重连、切换节点/出口正常，无闪退、无残留。

## 维护者说明（不进用户更新日志）

- CI 硬门禁（`.github/workflows/ci.yml`）：全量 `go test ./...`、`go vet ./...`、
  分层 `-race`（`./warp` 与 `. ./subout`，第三方 mihomo 不纳入 race 覆盖），
  移除 CI 成功路径自动 `gh release`，真机冒烟前不建 tag 不发包；
- race 失败根因：第三方 mihomo 的 `log.level` 全局变量被 `subout.Start` /
  `executor.ApplyConfig` 写、被 mihomo 路由协程与旧出站 finalizer
  （`autoCloseProxyAdapter.Close`）读；
- 修复：① `TestWARPBaseRendersKernelOutbound` / `TestInternalResolverIgnoresFakeIP`
  去掉不需要的 `external-controller`（消掉路由协程读）；② `subout` 新增
  `TestMain` 进程隔离，三个内核启动用例各自子进程执行，其余用例留在父进程 ——
  同一进程先后启动两次内核才会让旧出站 finalizer 撞上 `log.SetLevel`；
  三个用例仍在 `-race` 下执行，覆盖率不减（仅测试层改动，不动生产代码）；
- `TestBuildPsiphonConfigLoadsCleanly`、`TestUpstreamProxyDisablesTactics`
  在缺 `client.config` 时 Skip（真凭据不在主干）；
- 已知限制：本地 proot 环境不支持 `-race`，由 CI 覆盖；
- 未关闭 TODO：用合成 fixture 覆盖 `buildPsiphonConfigWithMode` /
  `buildPsiphonConfigTactics`；`TestMixedPortFallbackAfterWipeout` 目前是源码
  字符串断言，后续可改行为测试。

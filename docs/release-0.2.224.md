# 0.2.224 — 自检/退出提示不再误报，排名测速预算补齐（草稿）

0.2.223 作为内部冒烟版未发布；其连接/选速优化与诊断改动一并进入 0.2.224。
本稿在 0.2.224 真机复测通过后再定稿。

## 自检不再误报 `tunnel_unreachable`

真机 0.2.223 RU 轮：

```
[engine] 出口测速（经 mixed-port …）没拿到数据：没有收到数据（状态: HTTP 429）
[selfcheck] 隧道测速失败原因：proof.ovh.net → TLS context deadline exceeded
[selfcheck] … egress=567KB/s tunnel=n/a verdict=tunnel_unreachable
```

同一时刻 mihomo 有：

```
[TCP] 198.18.0.1:57400 --> proof.ovh.net:443 match Match using 订阅出口[openvpn-exit]
```

改动（`engine/selfcheck.go` 等）：

- `selfcheckRetryWorth` 增加目标侧/传输阶段失败模式：`TLS`、`首字节超时`、
  `状态: HTTP`、`HTTP 429`、`连接:`、`请求:`、`响应:` —— 命中后重测一次再判；
- `selfcheckVerdict` 新增参数 `tunnelWhy / egressFailed / routeMatched`：
  - 目标侧/429 或窗口内 mihomo 有 `[TCP]` 匹配：hint 写「测速目标本轮
    不可达/被限流（原因）…不能据此判定 tun 未接管」，不再断言 tun 没交包；
  - `routeMatched` 来自日志回调记录（`warpBackend.noteMihomoTCPMatch`，
    只认源地址 198.18.0.1 的 `--> <host>:<port> match Match using`）；
  - verdict 枚举字符串保持不变（Kotlin 侧无需改）。
- 本轮出口测速失败/无样本（`Engine.MeasureEgressViaLocalSocks` 返回 0）在
  `session` 打 `egressProbeFailed` 标志；`[selfcheck]` 不再把上一轮留下的
  `EgressBps=567KB/s` 当成「出口本身已证通」的证据。成功测速/新会话清掉标志。

## 退出清理与「上次没有正常结束」

- `VpnLog.markStart`：不再只看最后一行，改为在「上次启动标记之后」的最近
  40 行里找 `[app] 正常退出`。原来标记写在 `shutdown()` 开头，之后还有
  `[session] stopping -> idle`，导致每次正常断开都误报。
- 按 `ApplicationExitInfo.reason` 分类重启提示：
  - 4/5/6 → 崩溃/ANR；
  - 3 → 低内存被系统回收（LMK）；
  - 10/11/13（含真机遇到的 `o-stop(40)`）→ 用户/系统停止（不是崩溃）；
  - 取不到退出原因时只写「退出原因未明」。
- `subout.Stop()` 在 `executor.Shutdown()` 之后把日志回调换成空函数（不是
  nil），退场 WG/OpenVPN worker 的日志不再送进当前会话。

## 排名测速「测速被取消」

- `nativeRelayRankBudget` 4s → 8s：`MeasureViaLocalSocksTuned` 的建连/TLS 用
  `speedProbeConnectTO=5s`，4s 预算覆盖不了「建连 + 400ms 预热 + 1.2s 采样」。
  预算只在失败时耗尽，成功路径不变慢。
- `speedProbePathViaTO` 的取消原因区分 `测速被取消（预算耗尽）` 与
  `测速被取消（外层取消）`，保留「测速被取消」字样（自检重测 / 不记失败记忆
  的判据不变）。
- `relay_rank_test.go` 护栏改为按 `warp.SpeedProbeConnectTimeout()` 计算。

## 诊断项

- `[front] 前置小结` 同时输出「内核自报重握手 N 次（已销账口径）/ 会话累计 M 次」。
- `[protect]` 保留启动后快照，并在 `verifyNativeOpenVPNEgress` 成功/返回前
  （defer）补打一次，覆盖 OpenVPN 预热阶段新建的 `dial_target` socket。
- 每次内核配置生效后打印 `内核配置已应用（第 N 代）`；`Closing outdated
  proxy [warp-base]` 是 mihomo GC finalizer 在关旧一代对象，不是活跃前置。
- TCP 中继 MTU 文案统一：内层默认 1500 / 外层前置 1280 / tun 1192。

## 真机复测重点

1. selfcheck 不再因 429/TLS 超时误报 `tunnel_unreachable`，hint 说明目标侧/限流；
2. 断开后不再刷旧 mihomo/WG 日志；下次启动不再误报「上次进程没有正常结束」；
3. 排名测速不再频繁「测速被取消」，KR 类候选能正常测速或明确连接超时；
4. `[front] 前置小结` 出现「会话累计重握手」；
5. `[protect]` 能看到 `dial_target` 分类；
6. JP/RU/KR 连接、切换、退出均正常。

## 维护者说明（不进用户更新日志）

- 0.2.223 未发布，仅内部冒烟；其 CHANGELOG 条目已并入 0.2.224。
- 版本：versionName `0.2.224`、versionCode `227`。
- 未关闭 TODO：
  - `subout.Stop()` 不 join mihomo worker / 旧出站仍靠 finalizer 回收（本版
    只修日志与误报，不改第三方生命周期）；
  - Psiphon 两个真实凭据用例在缺 `client.config` 时 Skip，后续补合成 fixture；
  - `TestMixedPortFallbackAfterWipeout` 目前是源码字符串断言，后续可改行为测试；
  - 自检路由证据目前只覆盖 WARP+OpenVPN 路径的 mihomo 日志回调。
- 当前状态：未打 tag、未发 Release；等 0.2.224 真机复测通过后再手动发布。

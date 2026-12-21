# 0.2.224 — 自检/退出提示不再误报，排名测速预算补齐

0.2.223 作为内部冒烟版未发布；其连接/选速优化与诊断改动一并进入 0.2.224。
**真机复测（0.2.224）结论：排名测速 8s 预算、退出清理/误报消除、代际日志、
protect dial_target 均通过；JP/RU/KR 连接与切换正常，无阻塞问题。**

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

## 真机复测结果（通过）

1. selfcheck：JP/RU/KR 成功连接后为 `verdict=ok` / `egress_limited`，不再误报
   `tunnel_unreachable`；KR 第 5 次连接 delay 误判由 mixed-port 串行复核救回
   （`mixed-port 复核通过：中继 kr-220.125.128.62-1959 其实在转发`，耗时 42.2s）。
2. 退出：`stopping -> idle` 后不再刷旧 mihomo/WG 日志；重启不提示「上次进程没有
   正常结束」，误报消除；断开→重连多次正常。
3. 排名测速：KR 第 3 个节点两条候选均测出速度并按快慢选优
   （1183 KB/s vs 215 KB/s，`每条量 8s`），不再出现「测速被取消」。
4. 代际日志：每次内核配置生效依次打印第 1–5 代；`Closing outdated proxy
   [warp-base]` 能看出是旧代对象被 GC。
5. 小诊断：TCP MTU 文案统一；`[protect]` 交接后补打并覆盖
   `dial_target`（如 `dial_target=1/0,local_bind=2/0`，后续轮次 3/0、5/0）；
   `[front] 前置小结` 并列「已销账口径 / 会话累计」。
6. 基础回归：KR 前两个节点失败后正常换节点、JP/KR 成功、出口 IP 补全与 DNS
   自诊正常；短窗 11s 超时不记失败记忆；无闪退、无卡死、无残留系统 VPN 提示。

复测日志后半段（KR 第 3 节点救回至第 8 代收尾）补充确认：

- mixed-port 复核救回：KR 轮 delay 误判后「并行预热全灭 → mixed-port 串行复核
  通过：中继 kr-220.125.128.62-1959 其实在转发（delay 接口误判）」→ 连接成功、
  出口 IP 补全、测速 1593 KB/s、`verdict=ok`；
- 第 6 代双中继全灭且无握手/无 delay 报错时，正确跳过 mixed-port 复核（不盲救）；
- 第 7 代单候选：10 分钟内失败过也「不丢候选，短窗 11s 再试」，且只有 1 个候选
  时「不再换前置端点重来，直接换节点」；11s 短窗超时不记失败记忆；
- 第 8 代长轮：心跳 3 = 643ms → 心跳 4 Timeout → 心跳 5 = 163ms，`rawFlaps=0`、
  `slowStreak` 未连续触发，不误判「前置抖动」；前置小结 8/9 通（最长连续失败 1 次），
  `[protect]` `dial_target=9/0,local_bind=2/0`，累计成功 123、失败 0；
- 3 节点耗尽后「关闭系统 VPN（失败不留残留）」→ error → stopping → idle，
  正常退出标记出现，退出后无 mihomo/WG 日志继续刷；
- 第 6/7/8 代均打印「内核配置已应用（第 N 代）」。

## 非阻塞备注（记后续）

- `ipv6.icanhazip.com` 的 `dns resolve failed: couldn't find ip` 是无 IPv6 时的
  正常探针失败，不是 bug。
- 断开后 goroutines 仍有 200 左右（旧 mihomo worker 靠 GC 回收）；本版已解绑
  日志回调解决污染/误报，生命周期彻底回收记 0.2.225 优化。
- 若日志末尾停在已连接后的正常流量，可能是导出截断；从内容看无崩溃迹象。
- 第 8 代出现单条 `AUTH_FAILED`（出口候选登录不上），但最终错误摘要仍是
  trace/ipinfo/ip-api 的 Timeout/EOF/502，没有单独点出「含 N 条 AUTH_FAILED」；
  0.2.225 做「凭据失效单独标记 + 错误摘要注明含 N 条 AUTH_FAILED」。

## 维护者说明（不进用户更新日志）

- 0.2.223 未发布，仅内部冒烟；其 CHANGELOG 条目已并入 0.2.224。
- 版本：versionName `0.2.224`、versionCode `227`。
- 未关闭 TODO：
  - `subout.Stop()` 不 join mihomo worker / 旧出站仍靠 finalizer 回收（本版
    只修日志与误报，不改第三方生命周期）；
  - Psiphon 两个真实凭据用例在缺 `client.config` 时 Skip，后续补合成 fixture；
  - `TestMixedPortFallbackAfterWipeout` 目前是源码字符串断言，后续可改行为测试；
  - 自检路由证据目前只覆盖 WARP+OpenVPN 路径的 mihomo 日志回调。
- 发布方式：手动打 tag `v0.2.224` 并发布 APK；0.2.223 不单独发布；保留上一正式版回滚包。

# 0.2.248 — 泄漏监控补 stopLeakWatch/generation + GeoIP 漂移不误断；候选预算摘要

- 版本：`0.2.248`（versionCode 251）· 分支 `xehn-android`
- 回滚基线：`v0.2.247`；上一版说明 `docs/release-0.2.247.md`

## 1. P0 泄漏监控：stopLeakWatch 缺失 + 连打 3 次断熔

0.2.247 真机：没有重建 tun，却连打 3 次完全相同的
`出口 IP 14.241.241.129 (VN) 与节点 183.101.245.95 (KR) 不是同一个国家（warp=off…）`
并断开。

### 改动
1. `invalidateConnect()` 与 `shutdown()` 补调用 `stopLeakWatch()`
   （原先全仓库 0 处调用），`invalidateConnect()` 同时取消 `leakSwitchJob`。
2. `startLeakWatch(generation, nodeId)`：collector 只认本轮代数 ——
   `if (generation != connectGeneration) return@collect`，旧轮 collector 不能再
   拿上一轮 egressLeak 下结论。
3. 新增 `EgressLeakVerdict`（纯 JVM，可测）做定性：

   | 条件 | 判定 | 处置 |
   |------|------|------|
   | warp=off 且出口 IP ≠ 直连 IP | `geoip-drift` | 记死该节点（NodeProbeStore 10 分钟），换下一个，**不断熔** |
   | warp=off 且出口 IP = 直连 IP | `true-leak` | 断熔（真直连泄漏） |
   | warp=on / warp 未知 / 没量到直连 IP | `true-leak` | 断熔（无证据不放过） |

   直连 IP 用 `probeDirectEgressIp()` 量：`VpnService.protect(raw)` **在 connect 前**
   把 socket 排除出隧道，再直连 1.1.1.1 的 `/cdn-cgi/trace`（字面 IP，不依赖 DNS；
   SSLContext 默认工厂）。失败返回空串 → 走断熔。

   同步那一次泄漏检查与持续监控共用 `handleEgressLeak`。

新增日志（会落盘）：
- `[vpn] 出口泄漏定性：warp=off，出口 IP 14.241.241.129 ≠ 直连 IP x → 中继 GeoIP 漂移，跳过节点 kr-183.101.245.95-443 换下一个（不断熔）`
- `[vpn] 出口泄漏定性：warp=off，出口 IP x，直连 IP y（出口 == 直连 → 真直连泄漏）`

## 2. P1 候选握手预算用尽行带候选与失败摘要

0.2.247 真机：3/6 次首轮耗满 13s（候选握手 12.25–13.0s），次轮 4.5–6.1s 就过，
前置心跳 164–250ms 健康。

- `candidateWarmupBudgetError(parent, budget, sum, report)` 新增 `candidateWarmupSummary`
  （候选数 / 并行路数 / 通过数 / 失败摘要，最多列 6 个失败）。
- 日志示例：
  `OpenVPN 出口：候选握手总预算 13s 用尽（没有候选在窗口内通过）：本轮候选 24 个，已并行 24 路，预热通过 0 个，失败 24 个：kr-1.2.3.4-443: Timeout；… —— 本轮直接失败、换下一轮（不再等满单个候选窗口）`
- `FileLogPolicy.isConnectTrace` 放行「候选预热并行数」「候选握手总预算」。

## 关键文件

- `app/.../WarpVpnService.kt`：stopLeakWatch / generation / handleEgressLeak /
  probeDirectEgressIp / skipNodeAndReconnect
- `app/.../EgressLeakVerdict.java` + `app/src/test/.../EgressLeakVerdictTest.java`
- `.github/workflows/ci.yml`：新增「出口泄漏定性行为测试」步骤
- `engine/egress_native_openvpn_connect.go`：candidateWarmupSummary
- `engine/candidate_warmup_summary_test.go`
- `app/.../FileLogPolicy.java`：两条新白名单

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿；
  `EgressLeakVerdictTest`、`FileLogPolicyTest` 通过。
- Kotlin / APK 由 CI 编译验证（本地无 Android SDK）。

## 真机验收

1. 再遇国家不符：若 warp=off 且出口 ≠ 直连 → 出现「出口泄漏定性 … GeoIP 漂移 … 跳过节点」，
   不再出现「出口校验失败，已断熔」+ 断开；且 10 分钟内不再选该节点；
2. 若出口 == 直连（真直连）或 warp=on → 仍出现「出口校验失败，已断熔」并断开；
3. 断开 / 重连 / 切协议 / 停服务后，不再出现同一断熔连打 3 次；
4. 候选握手预算用尽时，出现带「本轮候选 N 个，已并行 N 路，失败 N 个：…」的那一行，
   并且落盘的日志里能看到「候选预热并行数」。

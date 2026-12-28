# 0.2.232 — 连接提速两处：16 路候选 + 出口校验 1s 先放行

- 版本：`0.2.232`（versionCode 235）· 分支 `xehn-android`
- 状态：**本地改动 + 单测通过；CI / 真机复测 / tag / Release 待做**
- 回滚基线：`v0.2.229`（APK sha256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`）
- 说明：0.2.230 / 0.2.231 未打 tag / 未发 Release，改动沿用；本版只改用户点名的两处连接速度。

## 1. 候选握手：并行 8 → 16，握手超时 4s → 2.5s

- OpenVPN 出口候选并行预热宽度 `1 + nativeEgressAltCount`：**8 → 16**
  （`nativeEgressAltCount` 7 → 15）；App 侧 `OPENVPN_GROUP_CAP` 10 → 18
  （仍严格大于名额数 16，失败记忆重排继续有效）。
- 首个候选预热通过即刻用它、其余候选的预热立刻取消（`wcancel()`），不排序、不等其余。
- WARP 前置单端点握手预算 **4s → 2.5s**（`nativeWARPHandshakeTimeout`，
  与 `warp.Options` 默认 2500ms 对齐）：死端点每次少等 1.5s，成功轮实测
  0.6–0.9s 握手，余量足够。

## 2. 出口校验与隧道建立并行：1s 超时先放行，确认回退才熔断

- 连接期出口校验从 `confirmEgressDataPlane`（12s 窗口重试，真机 1.9s）改为
  `confirmEgressDataPlaneQuick`：单次 trace 最多等 **1s**。
  - 1s 内拿到 trace 且 `warp=on` 或出口国家不符 → 该候选熔断，继续等下一条；
  - 1s 内拿到正常 trace → 直接放行；
  - 1s 内没结论 → **先放行连接**，日志写「先放行连接、后台继续补校验」。
- 放行后由 `markNativeEgressReady` 里已有的后台 trace 继续补校验：只有确认
  出口回退到 WARP/直连（`warp=on` / 国家不符）才写 `egressLeak`，App 泄漏监控
  据此熔断；同国不同 IP 仍按正常处理。
- `[耗时] WARP 试检` / `[耗时] 候选握手` / `[耗时] 出口校验` 三段耗时日志保留；
  1s 超时先放行的那行在括号里标注「1s 内无结论先放行」。

## 测试

- `engine/egress_verify_quick_test.go`：快判 1s 超时先放行（<1.5s 返回、日志齐全）；
  快判 `warp=on` 熔断该候选并换到下一条；放行后后台 trace 报 `warp=on` 会写
  `egressLeak`；WARP 握手超时等于 2.5s 且已接进 `warp.Dial`。
- `engine/egress_first_warm_test.go` / `egress_confirm_gate_test.go`：并行槽位
  改为 16，App 候选上限与引擎宽度合同的判据同步。
- `go test -count=1 ./...`、`go vet ./...` 全绿。

## 验收标准

- 缓存命中轮连续 3 轮成功，且每轮 ≤10 秒。
- 日志保留三段 `[耗时]`；失败轮仍 ≤30s。
- 出口回退到 WARP/直连时仍会熔断。

## 风险

- 16 条 OpenVPN 出站同时预热：内存/并发登录代价上升；同源并发登录的
  AUTH_FAILED 已按瞬态处理（0.2.228），不写冷却。
- 1s 先放行意味着「握手成功但数据面完全不通」的候选可能先报「已连接」，
  随后由后台 trace / 泄漏监控兜底；此前是等满 1.9s 定性。
- 出口校验从 1.9s 压到 1s 后，被跳过的确定性检查只是一次 trace（同国判断
  仍在后台资源里保留）。

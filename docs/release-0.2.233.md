# 0.2.233 — 连接耗时账目齐全 + 注册重试总预算 10 秒

- 版本：`0.2.233`（versionCode 236）· 分支 `xehn-android`
- 状态：**本地改动 + 单测通过；CI / 真机复测 / tag / Release 待做**
- 回滚基线：`v0.2.229`（APK sha256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`）
- 说明：0.2.230 / 0.2.231 / 0.2.232 未打 tag / 未发 Release，改动沿用。

## 1. 连接结束耗时与分段对不上：补六项分项账目

此前日志里有总耗时（`[diag] 连接结束 … 耗时=…`）和三段 `[耗时]`（WARP 试检 /
候选握手 / 出口校验），中间还有账号准备、tun 交给内核、候选构建等时间没有归属，
三项加起来永远对不上总耗时。

现在整轮 Connect 挂一块 `connectTiming` 账本（`engine/connect_timing.go`）：

- 日志先打 `连接结束 … 耗时=%.1fs（%dms）`，紧跟六个 `[耗时] 分项`：
  **账号准备、tun 建立、前置交接、候选握手、出口校验、其余**；
- 「其余」= 连接总毫秒数 − 前五项，保证分项（含其余）相加**严格等于**连接结束耗时；
- 五项都在连接窗口内互不重叠地计时；若以后有人接错计时点导致已计之和超过总耗时，
  从最大项裁剪掉多出的毫秒数，账目仍非负且总和相等。

各阶段口径：

| 阶段 | 覆盖 |
|---|---|
| 账号准备 | `loadOrRegisterAccount`（读缓存 / 现注册 / 回退旧凭据）全程 |
| tun 建立 | WARP+OpenVPN 内核接管系统 tun（dup → 内核 tun 入站 → REST API 就绪）；OpenVPN / Psiphon 的 `TunProvider` 回调 |
| 前置交接 | WARP 拨号（含缓存命中/试检）→ 交给内核（wireguard 出站或 warp-bridge）→ 交接数据面探测；纯 WARP 的拨号也计入 |
| 候选握手 | 并行预热到首个候选通过（全灭轮记整段预热） |
| 出口校验 | 切出口 + `confirmEgressDataPlaneQuick` |
| 其余 | 总耗时减去以上五项 |

原有三条细粒度 `[耗时]` 日志（`WARP 试检` / `候选握手` / `出口校验`）保留不动。

## 2. 候选并行 16 + 实际并行数

- 宽度已在 0.2.232 提到 16（`nativeEgressAltCount=15`，App `OPENVPN_GROUP_CAP=18`）。
- 本轮在预热开始时额外打印 `OpenVPN 出口：候选预热并行数 N（渲染候选 M 个，上限 16）`，
  N 是本轮实际起的 goroutine 数（不是上限，全灭轮也能看到）；首个通过时原有的
  `[耗时] 候选握手 … 并行 N 个候选` 继续保留。

## 3. 注册失败重试总预算封顶 10 秒

- `registerWithRetry` 现在统一走 `registerWithRetryBudget(ctx, registerTotalBudget, …)`，
  `registerTotalBudget = 10s`；总预算覆盖全部重试与 800ms 间隔。
- 每次尝试的 `http.Client` 超时 = 剩余预算 ÷ 还未试的次数（3 次均摊），所以
  单次 15s 的 `registerTimeout` 不会把整轮拖到 45 秒。
- 预算到点返回「注册重试总预算 10s 已用尽」；`LoadOrRegisterAccount` 走既有回退：
  直接用本地旧凭据继续连接，不删旧账号文件、不清内存账号。
- MASQUE / 前置 / 外层三个注册入口同样走 `registerWithRetry`，一并受限。

## 测试

- `engine/connect_timing_test.go`：
  - 五项 + 其余相加等于总耗时（10_000ms → 其余 1000ms）；
  - 已计之和超过总耗时时裁剪到总量且无负数；
  - 假后端完整 Connect：六个 `分项` 日志齐全，分项合计 = 连接结束耗时，六项之和 = 合计。
- `engine/warp/register_retry_test.go`：
  - `registerTotalBudget == 10s`；
  - 短预算（150ms）+ 5s 单次超时下，总耗时被压住、client 超时被摊短、错误含「总预算」。
  - 挂起代理（只收 CONNECT 不回应）下走真实 `LoadOrRegisterAccount`：实测约 10.0s
    返回旧账号，不删文件、不拖到 3×15s；
  - 每次尝试的 `fn` 现在接收带 deadline 的尝试级 ctx（一次尝试可能发多个 HTTP 请求，
    仅靠 `http.Client.Timeout` 约束不了整次尝试）。
- `go vet ./...`、`go test -count=1 ./...` 全绿。

## 验收标准

- 缓存命中轮：`账号准备 / tun 建立 / 前置交接 / 候选握手 / 出口校验 / 其余`
  六个分项齐全，分项合计严格等于连接结束耗时；原有三段 `[耗时]` 仍在。
- 成功轮 ≤10 秒；失败轮 ≤30 秒。
- 注册重试总耗时 ≤10 秒，超时后使用旧凭据继续连接。

## 风险

- 阶段账本只统计 Engine.Connect 窗口内的时间；Kotlin 在调用 Connect 之前建
  系统 tun 的时间不在本账本内（tun 建立这一项统计的是 Go 侧内核接管 / 回调建 tun）。
- 16 路候选并行与 10 秒注册预算只做单测/日志验证，真机复测前不打 tag、不发 Release。

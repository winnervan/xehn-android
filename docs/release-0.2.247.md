# 0.2.247 — 交接探测残窗跳过 + 节点准备 join 计时

- 版本：`0.2.247`（versionCode 250）· 分支 `xehn-android`
- 回滚基线：`v0.2.246`；上一版说明 `docs/release-0.2.246.md`

## 背景（0.2.246 真机）

- bypass-cn 下沉 mihomo 一次见效：`establishTun` 0.5–3.1s → **10–26ms**
  （路由 0–1ms、关旧 0ms、建接口 7–20ms）；5/5（100%）成功；
  #5 刷新纪录 **4.63s 引擎 / 4.74s 端到端**。
- 待抽查：真机打开一个国内站点确认直连分流生效（用户侧动作）。

## 改动 1：P1 跳过 ~400ms 残窗探测

真机 0.2.246 #2/#3：就绪等待 2s 失败后合并窗只剩 ~499ms，仍发第 1 次探测
（`ProbeProxyDelayContext` 的 2500ms 被裁成 ~399ms）→ 必然 Timeout；白丢
~400ms 后才轮到主动心跳（161/173ms）放行。

- `egress_native_warp_openvpn.go`：新增 `frontFirstProbeMinWindow = 1200ms`，
  第 1 次探测的阈值 `200ms → 1200ms`（`egress_native_warp_openvpn.go:424`）；
  跳过时 `msg = 「就绪等待后剩余窗口不足 1200ms，跳过这次注定超时的探测」`。
- 新增 `egress_front_skip_test.go`：
  - 窗口 1.0s（模拟就绪等待 1.5s）→ 跳过，日志出现「跳过这次注定超时的探测」且「探测 2 次」；
  - 窗口 1.7s（模拟等待 0.8s）→ 不跳过，「探测 3 次」。
- 预期日志：
  - 不再出现 `探测 1 次` + `前置心跳 662/923ms`（那 400ms 白等）；
  - 改为就绪等待 2001ms 后直接 `前置心跳 1：161 ms … 直接放行`；
  - 汇总行仍是 `总用时 ~2660ms（就绪等待 2001ms，探测 0 次，窗口 2500ms，前置心跳 161ms）`。

## 改动 2：P2 节点准备补 join 计时

`WarpVpnService.connectLoop` 开头 `pendingPrepareJob?.join()` 位于
`click.dialing`（L1182）与 `click.picked` 之间 → 计入「节点准备」。
0.2.246 #1「节点准备 2247ms」而「预注册 3001ms」已单独记过，差额就在这一段。

- join 前后 `System.nanoTime()` 计时；`joinMs > 200` 打一行
  `[vpn] 节点准备：等待预热完成 Xms（pendingPrepareJob.join，计入节点准备）`。
- `FileLogPolicy` 白名单加「等待预热完成」；`FileLogPolicyTest` 补 1 条用例。
- 对账：节点准备 ≈ joinMs + 节点准备分项（取节点/选点/写出口）。

## 未做（后续）

MainActivity 裸 Thread / 过期 settings、ModeScreens.reloadNodes() 同步 JNI、
日志 LazyColumn key、磁贴轮询 —— 本轮未动。

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿；
  `FileLogPolicyTest` 通过；`TestHandoffSkipsDoomedProbeInShortWindow` /
  `TestHandoffKeepsProbeWhenWindowEnough` 通过。
- Kotlin / APK 由 CI 编译验证。

## 真机验收

1. 再出现「就绪等待未成」的轮次：汇总行应显示 `探测 0 次` + `前置心跳 Xms`，
   总用时约 2.0s + 心跳（比原来少 ~400ms）；
2. #1 类型的长节点准备：出现「等待预热完成 Xms」行（落盘），且它与
   「节点准备分项」相加 ≈ 点击日志里的「节点准备」；
3. 成功率保持 5/5，engine 分项不高于 0.2.246。

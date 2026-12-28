# 0.2.234 — 候选补满 16 + 候选握手总预算 8 秒

- 版本：`0.2.234`（versionCode 237）· 分支 `xehn-android`
- 状态：**本地改动 + 单测通过；未 commit / 未 push；真机复测待做**
- 回滚基线：`v0.2.229`（APK sha256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`）
- 说明：0.2.230–0.2.233 未打 tag / 未发 Release，改动沿用。

## 1. 渲染候选不足 16 时从节点池补满

App 交来的同国候选可能不足 16 个（或其中部分配置无效）。两条 OpenVPN 出口渲染路径
（WARP+OpenVPN 的 `buildWARPOpenVPNEgress`、订阅模式的 `buildNativeOpenVPNEgress`）
现在都会在解析完 App 候选后检查数量：

- 不足 `1 + nativeEgressAltCount`（16）时，从 VPN Gate 节点池补位；
- `egressTopUpPool` 过滤掉已出现过的 ID（含解析失败的）与无配置节点，并**用户所选
  国家优先**、同国不够再跨区；跨区数量在日志中明确写出；
- 补入节点同样走 `ParseOpenVPNConfig` + `nativeOpenVPNProxy` 校验，无效配置不会进入
  渲染；补满仍不足时打一行剩余数量日志；
- 日志样例：
  `OpenVPN 出口：渲染候选 2 个不足 16，从节点池补入 14 个（同国 10，跨区 4），共 16 个`。

## 2. 候选握手总预算封顶 8 秒

- 新增 `nativeWarmupTotalBudget = 8 * time.Second`；
  `verifyNativeOpenVPNEgress` 的并行预热共用这个 deadline，单候选窗口（20s/12s/11s）
  也被截到不超过 8s。
- 到点立即 `wcancel()` 取消其余候选，**不进入 mixed-port 串行复核**，直接返回
  `errCandidateWarmupBudget`：日志 `候选握手总预算 8s 用尽（没有候选在窗口内通过），
  本轮直接失败、换下一轮（不再等满单个候选窗口）`。
- 该错误文本含「OpenVPN 中继」，不会计入账号失败连击（不重置 WARP 账号）。
- 整轮预算 `nativeWARPModeConnectBudget` 同步从 25s 收紧到 **15s**：失败轮最迟
  15s 报「连接超时」；缓存命中成功轮目标仍 ≤10s。

## 测试

- `engine/egress_topup_budget_test.go`：
  - WARP+OpenVPN：App 交 2 个候选 → 渲染 16 个（原始 2 + 同国 10 + 跨区 4），
    并断言日志写明「补入 14 个（同国 10，跨区 4）」；
  - 订阅模式 + OpenVPN 同样补到 16；
  - `nativeWarmupTotalBudget == 8s`、`nativeWARPModeConnectBudget == 15s`；
  - 假内核控制器让出口握手全部挂住，`verifyNativeOpenVPNEgress` 约 8.0s 返回
    `errCandidateWarmupBudget`（不是 20s 窗口），日志含预算用尽文案。
- `engine/account_failure_test.go`：候选握手预算错误按 OpenVPN 中继失败处理，
  不计入账号失败。
- `go vet ./...`、`go test -count=1 ./...` 全绿。

## 验收标准

- 候选不足 16 时渲染结果补满到 16 再预热。
- 候选握手总耗时 ≤8s，超时本轮立即失败，由上层换下一轮。
- 缓存命中成功轮 ≤10s；失败轮 ≤15s 报错。

## 风险

- 同国候选不足时允许跨区补位（数量写日志）；用户固定地区选择时，后续若需要严格
  不越境，可把补位限制为同国。
- 候选握手 8s 截断时不会把被取消的候选写入失败记忆（窗口 ≤8s < 短窗阈值），
  下一轮仍可重试它们。

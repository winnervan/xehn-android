# Xehn 0.2.251

> 定版：连接链路、前置超时与 UI 收尾均已到位，本版只修一处日志计数并发布。

## 本版（0.2.251）

- **日志计数修复**：候选握手总预算摘要里的「已并行 N 路」改用实际发射数
  （`candidateWarmupSummary.spawned` 随 `launchMore()` 的 `next++` 更新）。
  上限 5 路滑动窗口、0 失败时 8 个候选不再误报「已并行 8 路」，应为「已并行 5 路」。
  回归用例 `TestCandidateWarmupTotalBudgetCapsAt13s` 扩为 8 个候选并断言
  「本轮候选 8 个」「已并行 5 路」。

## 自 v0.2.237 以来的主要变化

- **前置 / 连接观测**
  - 0.2.244–0.2.248：`probeNow` 独立预算（2200ms）、`frontProbeNowTimeout` 被裁短
    时判 `frontProbeUnknown`（不再 1400ms 误杀）、就绪等待与合并窗 2.5s、
    心跳 2000ms；跳过残窗探测阈值 1200ms；候选握手预算摘要（候选数/并行路数/
    失败节点）；出口泄漏带 `warp=` 与 GeoIP 漂移区分。
  - `establishTun` 三截计时（路由/关旧/建接口）与命中组、节点准备分项与 join 计时。
- **性能**
  - 0.2.246：bypass-cn 分流下沉 mihomo，系统 VPN 只导 `0.0.0.0/0` ——
    `establishTun` 从 0.5–3.1s 降到 10–26ms。
  - 0.2.250：折中 `2.5s + 2.0s`（probeNow 2.2s），健康握手 2160/2282/2383ms
    一次通过，死轮 ~4.5s。
- **UI / 架构收尾（0.2.250）**
  - MainActivity 裸 Thread → `prepScope`（`onDestroy` 取消）；去掉过期
    `settingsSnapshot`。
  - `ModeScreens.reloadNodes()` → suspend + IO；日志 LazyColumn 稳定 key
    （`EngineBridge.logIdRing` → `VpnState.logIds`）；磁贴状态驱动轮询。

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿。
- CI：engine / apk 全绿（本 tag 同提交）。
- 真机（0.2.250）：成功率 5/5；建 tun 11–41ms；#5 引擎 5.29s / 端到端 5.52s；
  取消 325ms 收尾。

## 回滚

- 回滚基线：`v0.2.250`（APK 资产可从其 tag 重建 / 或直接回退到上一 Release）。

# 0.2.244 — 连接等待台帐 + 两个回归修复

- 版本：`0.2.244`（versionCode 247）· 分支 `xehn-android`
- 回滚基线：`v0.2.243`；上上版 `v0.2.242`
- 状态：本地 Go / 纯 JVM 测试通过；CI 通过后真机复测，再手动打 tag / 发 Release

## 一、回归修复（先看这个）

首版 0.2.244 真机：成功率 5/5 → 3/5，两次整轮 41–45s。

| 级别 | 问题 | 处理 |
|------|------|------|
| P0 | `waitWarpBaseReadyPerTryMs = 700` 把冷启 warp-base 的 WireGuard 握手（1.5–1.7s）掐死；真机 14/14 次「就绪等待未成，轮询 3 次，单次预算 700ms，最后一次：内核回 0ms」 | 改回 **2000ms**；`localAPITransport` 连接池保留 |
| P0 | `frontProbeNowTimeout = 1500` 被 `ProbeProxyDelayContext` 的 100ms 余量裁成 1400ms，内核 504 先到 → `frontProbeDead` 直接摘端点；真机 11 次心跳「失败」全卡在 1400–1412ms，而熬过 690–733ms 的 3 次（实测 174/204/169ms）全部连上 | 预算改 **2700ms**（> `frontHeartbeatTimeout` 2500ms + 余量）；并在 `probeNow` 里先算「这次实际能用的预算」，**只要被裁短就把结果判 `frontProbeUnknown`**，单独计「被裁切超时」，不计心跳成败、不判死；小结里单列 |
| — | establishTun 复连 626–1175ms 是否撞 400ms 固定等待 | 已破案：5/5 全部「命中第 1/2 组」，与 400ms 无关，是 OPPO 系统 `Builder.establish()` 的 IPC 波动；**保留现有兜底不改** |

## 二、日志改进（真机 0.2.244 四项）

| 项 | 日志变化 |
|----|----------|
| P0-a 主动心跳 | 新增 `[front] 前置心跳被裁切超时（第 N 次，预算只剩 Xms < 2600ms）：… —— 不计入心跳成败，不判死`；汇总行 `前置交接探测：总用时 Xms（就绪等待 Yms，探测 N 次，窗口 2500ms，前置心跳 Zms）` |
| P0-b 就绪轮询 | `前置就绪（…，轮询 N 次，单次预算 2000ms，前 N 次未成：…）` / `前置就绪等待未成（…）`；`speed.go` 复用包级 loopback `http.Transport` |
| P1-a establishTun | 末组前 `[vpn] 最后一组前等旧 tun 接口回收 Xms（第 N/M 组 …）`；`[vpn] establishTun 耗时 Xms（fd=…，MTU=…，命中第 N/M 组（…）本组 Xms[，其中等待 Yms]）` |
| P1-b 节点准备 | `[vpn] 节点准备分项（共 Wms）：取节点 Xms，选点 Yms，写出口 Zms[，其中刷新节点 Rms]`（仅 >200ms 时打） |

## 关键文件

- `engine/egress_native_openvpn_connect.go`：`waitWarpBaseReadyPerTryMs = 2000`
- `engine/front_watch.go`：`frontProbeNowTimeout = 2700`；被裁短 → Unknown + `clipped` 计数
- `engine/subout/speed.go`：`localAPITransport`（保留）
- `engine/front_clip_test.go`：新增用例
- `app/.../WarpVpnService.kt`、`FileLogPolicy.java`：逐组计时与节点准备分项、白名单

## 验证

- 本地：`go vet ./...`、`go test -count=1 ./...`（engine / subout / warp）全绿；
  `go test ./ -run 'TestProbeNow|TestFrontProbeNowBudget'` 通过。
- `FileLogPolicyTest` 通过（含 0.2.244 新增 5 条）；Kotlin / APK 由 CI 编译验证。

## 真机验收（待用户确认）

1. 连着点 5 次：应 5/5 成功，且不再出现「前置就绪等待未成（单次预算 700ms）」；
2. 每轮汇总行带「前置心跳 Zms」，且其值 > 1400ms 时不再出现心跳失败/摘端点；
3. 若出现「前置心跳被裁切超时」→ 说明预算仍被裁（整轮 ctx 快用尽），该次不计成败；
4. `establishTun 耗时` 带命中组与「其中等待」；复连仍是第 1 组 → 证实 IPC 波动；
5. 「节点准备分项」在首连（>200ms）出现，选点/取节点数值能指向具体落点。

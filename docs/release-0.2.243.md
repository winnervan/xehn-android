# 0.2.243 — 第五轮连接审计落地（端点缓存时机 / 计时首记 / 探测汇总 / 白名单）

- 版本：`0.2.243`（versionCode 246）· 分支 `xehn-android`
- 回滚基线：`v0.2.242`（发版时确认 APK sha256）
- 状态：本地 Go 测试与纯 JVM 测试通过；CI 通过后真机复测，再手动打 tag / 发 Release

## 本版改动（AI Studio 第五轮连接审计 4 条）

| # | 级别 | 问题 | 处理 |
|---|------|------|------|
| 1 | P0 | 探测前写入缓存且末次失败未清除（#4 R1 的 8.6.112.252:2408 在探测前就进 24h 缓存，末次重试失败跳过 forgetEndpointIf） | `rememberEndpoint` 移到内核交接+探测通过（`kerr == nil`）之后并打「前置端点探测通过，存入 24h 缓存」；`errWarpBaseNoDataPlane` 失败无条件 `forgetVerifiedEndpoint` + `forgetEndpointIf`（不看 try），用户取消不摘 |
| 2 | P0 | `ConnectClickTiming.picked()` 缺首次保护（多轮重试被 R2 覆盖，R1 的 12s 算成「节点准备」） | `picked()` 只记第一次；新增 `nodesRefreshed(ms)` 累加刷新节点耗时，点击日志单列「其中刷新节点 Xms」 |
| 3 | P1 | 前置探测总耗时超出合并窗口（第 1 次 162ms 已通，分项「前置探测」4369ms） | 探测收尾打「前置交接探测：总用时 Xms（就绪等待 Yms，探测 N 次，窗口 2500ms）」；合并窗口用尽导致的客户端超时按 Timeout 处理（不再直接返回「控制器探测前置失败」）；`ProbeProxyDelayContext` 给 ctx 截止留 100ms 余量 |
| 4 | P1 | 白名单漏放 establishTun 耗时 | `FileLogPolicy` 放行「establishTun 耗时」「节点列表为空」「前置交接探测」 |

## 关键文件

- `engine/egress_native_warp_openvpn.go`：`rememberEndpoint` 移到成功分支；失败无条件摘端点；探测汇总与合并窗口超时容错
- `engine/subout/speed.go`：`ProbeProxyDelayContext` 的 ctx 余量
- `app/.../ConnectClickTiming.java`、`WarpVpnService.kt`：`picked()` 首记、`nodesRefreshed`
- `app/.../FileLogPolicy.java`：三条新白名单行

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿（engine / subout / warp）。
- 纯 JVM：`javac`/`java` 通过 `ConnectClickTimingTest`、`FileLogPolicyTest`。
- Kotlin / APK 由 CI 编译验证（本地无 Android SDK）。

## 真机验收（待用户确认）

1. 失败轮之后下一次连接的日志不再先试同一坏端点（无「端点命中缓存 <坏端点>」），
   成功轮出现「前置端点探测通过，存入 24h 缓存」；
2. 多轮重试的点击耗时日志「节点准备」不再包含上一轮时长（picked 首记），
   并出现「其中刷新节点 Xms」；
3. 每次连接出现「前置交接探测：总用时 Xms（就绪等待 Yms，探测 N 次，窗口 2500ms）」，
   其数值能对上前置探测分项；
4. 导出日志里能看到「establishTun 耗时 …」与「节点列表为空…」行。

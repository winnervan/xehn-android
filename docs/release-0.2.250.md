# 0.2.250 — 前置超时折中 2.5s + 2.0s；UI / 架构收尾

- 版本：`0.2.250`（versionCode 253）· 分支 `xehn-android`
- 回滚基线：`v0.2.249`；上一版说明 `docs/release-0.2.249.md`

## 1. 前置超时折中（2.5s + 2.0s）

| 常量 | 0.2.249 | 0.2.250 |
|------|---------|---------|
| `warpBaseReadyWindow` | 3s | **2500ms** |
| `waitWarpBaseReadyPerTryMs` | 3000ms | **2500ms** |
| `frontProbeTimeoutMs`（合并窗） | 3000ms | **2500ms** |
| `frontHeartbeatTimeout` | 2500ms | **2000ms** |
| `frontProbeNowTimeout` | 2700ms | **2200ms** |

- 2.4s 内完成的一次连续通过保住；死轮成本从 ~5.7s（3s 就绪 + 2.7s 心跳）压回 ~4.5s。
- 约束：单次预算 ≥ 窗口（不被窗口掐断重发）；probeNow 预算（2200） ≥ 心跳（2000）+ 100ms 余量。
- `TestWarpBaseReadyWindowIs2500ms` 钉住以上五个值与两条约束。

## 2. UI / 架构收尾

1. **MainActivity 裸 Thread → 协程**：新增 `prepScope = CoroutineScope(SupervisorJob()+Dispatchers.IO)`，
   `onDestroy` 里 `cancel()`；首启预注册改为 `prepScope.launch { ... }`。
2. **过期 settings**：删掉 `settingsSnapshot` / `latestSettings()`；授权弹窗回调改用
   `SettingsStore.load(this)`（每次设置改动都已落盘），composition 不再写字段。
3. **ModeScreens.reloadNodes() 同步 JNI → suspend + Dispatchers.IO**：其余调用点本就在
   `scope.launch` / `LaunchedEffect` 里，只有删除订阅的 `onClick` 补 `scope.launch { reloadNodes() }`。
4. **日志 LazyColumn 稳定 key**：`EngineBridge` 新增 `logIdRing`（与 `logRing` 同步增删的单调
   行号 `nextLogId`），`VpnState.logIds` 随 `logs` 一起发布；`HomeScreen` 日志面板改用
   `itemsIndexed(visibleLogs, key = { idx, _ -> visibleIds[idx] })`，长度不齐时退回位置 key。
5. **磁贴轮询**：`VpnQuickTileService` 去掉 `Handler` 与固定 800ms/3s 两拍，改成
   `pollTileUntilSettled(wantConnected)`：连接等 `connected`、断开等「既不 connected 也不 busy」，
   15s 兜底，`onStopListening`/`onDestroy` 取消；`onStartListening` 仍即时刷新。

## 关键文件

- `engine/egress_native_openvpn_connect.go`：窗口/单次预算常量
- `engine/egress_native_warp_openvpn.go`：`frontProbeTimeoutMs`
- `engine/front_watch.go`：`frontHeartbeatTimeout`、`frontProbeNowTimeout`
- `app/.../MainActivity.kt`、`ui/ModeScreens.kt`、`ui/HomeScreen.kt`、`EngineBridge.kt`、`VpnQuickTileService.kt`

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿。
- Kotlin / APK 由 CI 编译验证（本地无 Android SDK）。

## 真机验收

1. 健康轮：就绪等待常见值 ~1.4–2.4s，2.4s 内的握手应一次连续通过；失败轮总时长
   应回到 ~4.5s（不再 ~5.7s）；
2. `前置交接探测` 汇总行窗口显示 2500ms；
3. 首启/点连接不再有裸线程，日志面板滚动时不再整列跳动；磁贴慢连（5–8s）时最终能正确显示已连接。

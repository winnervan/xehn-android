# 0.2.238 — 审计建议落地（稳定性 / 主线程 IO / 安全加固）

- 版本：`0.2.238`（versionCode 241）· 分支 `xehn-android`
- 回滚基线：`v0.2.237`（APK sha256 `4839959ce7bd5fde1be6106b638e315deae2c708a68c1cf8b8783a79c714ad38`）
- 状态：本地 Go 测试通过；CI 通过后真机复测，再手动打 tag / 发 Release

## 本版改动（对应 2026-12-31 审计 15 项）

| # | 级别 | 问题 | 处理 |
|---|------|------|------|
| 1 | P0 | `scheduleAutoSpeedSwitch()` 在 Main.immediate 上调阻塞的 `e.disconnect()` / `closeTun()` | 整段搬进 `withContext(Dispatchers.IO)`；后台任务读设置同样走 IO |
| 2 | P1 | 5 分钟测速漏判模式：`!openvpn` / `isSubscription` / `isProxyMode` | 新增 `autoSpeedAllowed(s)`，启动 + 每轮都判 |
| 3 | P1 | `MeasureNativeOpenVPNExitSpeed()` 用 `context.Background()`，断开时取消不了 20s 拨测 | 引擎登记 `speedCancel`，`CancelLongTask`（`Disconnect` 会调）立即取消 |
| 4 | P2 | `release.yml` 推 tag 时 ci 还没跑完就失败；`grep -oP` 解析版本号 | 轮询等同提交 ci（≤15 分钟，全失败立即报错）；POSIX `sed` 解析并拒绝空值 |
| 5 | P1 | `VpnLog.readAll()` 与裁剪/清空不同锁，导出可能截断 | `readAll` / `readLast` 与裁剪同一把锁 |
| 6 | P1 | `EngineBridge.engineOrCreate()` 并发双建；`_state.value = _state.value.copy()` 非原子 | 双检锁 + 私有 `createEngineLocked()`；全部改 `MutableStateFlow.update` |
| 7 | P2 | 测速跳过提示不显示实际在用出口 | 引擎 skipped JSON 带实际出口节点 ID，界面提示显示它 |
| 8 | P2 | 主线程日志 IO / JNI | 首页轮询 refresh、日志分享/复制、出口信息重试挪 IO；主线程 `note()` 入队单线程落盘 |
| 9 | P2 | `connecting → connecting` 状态机报错 | `Connect` 在 connecting 中直接忽略并记一行 |
| 10 | P2 | ProGuard 整包 keep `com.xiaohe.vpn.**` | 去掉整包 keep，只保留 gomobile 类与四个 JNI 回调方法 |
| 11 | P2 | `allowBackup="true"` | 改 false，并新增 `data_extraction_rules.xml` 排除云备份/设备迁移 |
| 12 | P2 | 签名口令硬编码 | 支持 `XEHN_CI_STORE_PASSWORD` 环境变量 / `xehn.ci.storePassword` 属性覆盖（公开 debug 证书保留兜底值） |
| 13 | P2 | HomeScreen / ModeScreens 主线程 IO | 首页轮询、日志读写、出口重试均已 IO；订阅列表原本已在 IO |

## 验证

- 本地：`go test -count=1 ./...`、`go vet ./...` 通过。
- 新增测试：`TestCancelLongTaskCancelsNativeExitSpeed`、`TestConnectWhileConnectingIgnored`；
  更新 `TestAutoSpeedWatchWiring` 的守卫断言。
- Kotlin / APK 由 CI 编译验证（本地无 Android SDK）。

## 真机验收（待用户确认）

1. 连接后自动换节点时界面不卡、无 ANR 痕迹；
2. 订阅 / 代理 / 固定节点模式下不再出现「自动测速」日志；
3. 断开时正在跑的原生出口测速立即停止（日志不再继续）；
4. 测速跳过提示显示实际在用的出口节点；
5. 日志导出/分享正常、文件完整；
6. 安装后应用数据不参与 Google 备份。

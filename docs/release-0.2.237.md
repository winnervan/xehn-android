# 0.2.237 — 日志降级

- 版本：`0.2.237`（versionCode 240）· 分支 `xehn-android`
- 回滚基线：`v0.2.229`（APK sha256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`）
- 状态：本地测试通过，CI 通过后打 tag / 发 Release

## 规则

- `vpn.log`（以及外部镜像）只写四类关键行：
  1. **自动换节点**（切换行与「自动换节点重建失败」）；
  2. **连接失败**（引擎的 `[engine] 连接失败: …`、App 的失败收尾与异常）；
  3. **账号重置**（`WARP 账号已重置…` 两侧文案）；
  4. **连接结束分项**（`[耗时] 分项 …`、`分项合计 …`、`[diag] 连接结束…`、
     `[耗时] 单次点击连接结束…`）。
- 正常后台测速、候选/出口测速结果、mihomo DNS/规则/连接明细、逐候选握手等
  流水**不写文件**；仍镜像 logcat 并保留在界面内存环形缓冲，界面与导出逻辑不变。
- 崩溃记录、启动标记、上次未正常退出/退出原因继续 `appendUrgent` 直接落盘，
  保证下次启动的崩溃判断与正常退出识别不受日志降级影响。
- 四类关键行同时免限流与 mihomo 明细过滤；「自动换节点」单行不会因洪泛闸门丢失。
- 导出：`EngineBridge.logsText()` 从 `VpnLog` 文件读全量，自动换节点行经
  `EngineBridge.note` → `VpnLog.append` 落盘，导出文件必含该行。

## 实现

- 新增 `app/src/main/java/com/xiaohe/vpn/FileLogPolicy.java`（纯 JVM）：
  `classify(line)` / `keepInFile(line)`，四类 + `NONE`；
  `[vpn]` 开头且含「失败」的收尾行归为连接失败，`清理旧连接失败` 排除。
- `VpnLog.appendInternal`：`persist = urgent || FileLogPolicy.keepInFile(line)`，
  `keep = persist || mustKeep(line)`；`writeLineLocked` 增加 `persist` 参数，为
  false 时只镜像 logcat；限流汇总与 mihomo 省略汇总固定 `persist = false`。
- `CrashGuard` 启动/未正常结束/退出原因三处改为 `appendUrgent`。

## 测试

- `FileLogPolicyTest`：四类保留、正常测速与 DNS 明细丢弃、`清理旧连接失败`
  不误判、空行与 null 返回 NONE。CI 的 apk 任务新增执行步骤。
- `TestLogDegradeWiring`：VpnLog 白名单接线、汇总行不落盘、urgent 落盘、
  `EngineBridge.note` 与导出链路、CI 步骤存在。
- 本地 `go test -count=1 ./...`、`go vet ./...` 通过；Kotlin/APK 由 CI 编译验证。

## 验收标准

- 连接过程中导出日志，文件里不再出现正常后台测速、mihomo DNS 明细等流水；
- 自动换节点发生时，导出日志文件里能看到
  `[vpn] 自动换节点：…；使用现有重建流程切到 …`；
- 连接失败、账号重置、连接结束分项仍完整保留，崩溃/正常退出判断不受影响。

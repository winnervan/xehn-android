# XEHN handoff

## 版本/分支
- 分支 `xehn-android` · 版本 `0.2.229`（versionCode 232）· 代码提交 `4daad39`
- 2026-12-27 真机复测通过（三项守卫修复全命中，无阻塞项）；CI run `52054944572`（head `4daad39`）全绿（engine / apk ok，frontlive skipped）；之后的纯文档提交（含 tag 指向的 `0a791d7`）被 `**.md`/`docs/**` paths-ignore 跳过，不触发新 run
- 发版资产：`xehn-0.2.229.apk`（91 MB）sha256 `86be59f6…ee90a89`，来自 run `52054944572`（代码 `4daad39`）的 `xehn-apk` artifact
- 2026-12-27 正式包轻量冒烟通过（手机上安装的 base.apk sha256 与资产一致）：连接 26.7s → 已连接（韩国 KR，系统 VPN/OpenVPN，AmneziaWG）；连接中测当前节点提示「当前出口在用，本轮测速已跳过」；断开 connected → stopping → idle 无残留；断开后测当前节点 1/1 握手成功 2206ms · ≈355 KB/s；重连 28.9s 成功（出口 218.236.71.126 KR）后再测当前节点再次跳过
- 回滚基线：`v0.2.228`（APK sha256 `8b64d48bc9dca2d3a78c68173bb7c3d91711648053934b926b9db5349d320969`）；更早 tag/Release 保留不动
- tag `v0.2.229` 已打并 push（`0a791d7`）；Release 已发布（Latest，资产 `xehn-0.2.229.apk`，SHA256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`）
- 上一版交接：`archive/handoff-0.2.228.md`

## 未完成
1. 0.230 待办见 `docs/backlog.md`（守卫提示节点名显示、断网旧路径 vs 本地失效分类、connecting->connecting 竞态、tun1 命名、日志截断等）

## 已修（0.2.229）
- 断开 / 停止时取消刷新、测速长任务（`Engine.Disconnect` 入口，含 idle 早退前）
- 断开后复位「当前出口不测」守卫：`clearOpenVPNExit()` 只清 `openvpnIDs`，保留 wanted/Label/Country；
  全跳过返回哨兵 `errProbeSkippedCurrentExit` → `{"ok":true,"skipped":true}`，界面提示
  「当前出口在用，本轮测速已跳过（先断开或换一个出口再测）」
- 连接中不测当前出口的保护不变（`probeSkipLiveIDs` / `isCurrentEgress` 未动）

## 风险
- 长任务若卡在不响应 ctx 的阻塞调用里，goroutine 可能稍后才退出（令牌已提前归还，不卡界面）
- 守卫提示节点名与实际在用节点可能不一致（0.230 修，仅显示精度）
- 「断开取消长任务」「独占登录两次 AUTH_FAILED 冷却」真机仍未命中，只有单测覆盖

## 下一步
- 开 0.230（先做 `docs/backlog.md` 第一条：守卫提示显示实际胜出出口）
- 本地 Go 测试：`cd engine && /root/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.3.linux-arm64/bin/go test -count=1 ./...`

## 验收标准
- 连接中测当前节点提示「跳过」且不断连；断开后可测；重连后重新拦截
- 刷新 / 测速中点断开：日志不再刷旧 WARP 握手 / 「无可用端点」；断开后立即再测速可用
- 常规连接、断开、重连与 0.2.228 无回归

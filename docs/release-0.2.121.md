# 0.2.121 · 日志写一份到外部目录：排查不用再「复制粘贴」

## 为什么

这一整晚的排查都是同一个流程：用户在 App 里点「分享日志」→ 复制 → 发给我 →
我在 400 行里找证据。三处瓶颈：

- **内部 `filesDir` 外部读不到**：真机无 root，包又不是 debuggable（R8 需要显式关掉
  `debuggable`），`run-as` 直接拒绝；
- **logcat 只有环形缓冲**：实测 400 行、几分钟就滚完，昨天的现场今天没了；
- 所以只能靠人手搬运。

而 `/sdcard/Android/data/<包名>/` 是 **ADB shell（uid 2000）/ Shizuku 可以读的**。

## 改法

`VpnLog` 在写内部文件之后，**再写一份**：

```
/sdcard/Android/data/com.xiaohe.vpn/files/logs/xehn.log
```

- 独立 try：外部写失败（机型限制、盘满）不允许连带关掉主日志；
- 超过 8 MB 重新开始（外部这份只保留最近一段）；
- 启动时打一行 `[log] 外部日志镜像 <路径>（<字节数>）` —— 先确认「这个文件有没有在长」，
  再谈内容；
- 它同时解决「用户自己导出」：文件管理器里就能看到，不用进 App 截图。

## 能读出什么

```bash
adb shell cat /sdcard/Android/data/com.xiaohe.vpn/files/logs/xehn.log | tail -400
```

Shizuku 环境同理。于是「[selfcheck] 贴给我」这一步可以省掉 —— 我自己取。

## 边界

- 这**不是**新增外发通道：文件在应用自己的外部目录里，不上传、不联网；
- 卸载 App 时随目录一起删除（Android 11+ 会清 `Android/data/<包名>`）；
- 只给排查用，日志里本来就有 token/账号吗？—— 没有：`account.json` 的私钥只写
  `filesDir/engine/`，日志里只有端点与速度数字。

# 0.2.131 · 修「界面没响应、刷新不动」：主线程不再碰磁盘

用户报障（2026-12-10 22:3x，0.2.130）：**xehn 没响应，刷不了节点。**

## 两处主线程阻塞（都是我自己引入/遗留的）

### 1. 日志外部镜像每行 fsync（0.2.121 引入）

`VpnLog` 写内部文件之后，又**同步**写一份到
`/sdcard/Android/data/com.xiaohe.vpn/files/logs/vpn.log`，而且每行都 `flush()`。
而 `note()` 会被界面线程和服务线程调用 —— mihomo 高峰能打到 200 行/秒，
等于每秒两百次 fsync 到模拟存储。表现就是「点了没反应」。

**改法**：外部镜像改成异步队列。

- 调用方只入队（`ArrayDeque`，上限 4000 行，超了丢中间并留一行说明）；
- 单独线程每 400ms 批量落盘一次；
- 落盘用 `FileOutputStream(f, true)` 短连接，不长期持 writer（用户用 `adb shell`
  动过文件也不会写成半截）；
- 内部日志保持不变（应用私有目录、单次 flush，本来就是原设计）。

### 2. 节点列表在组合线程读（历史遗留）

```kotlin
- val nodes = remember(settings.openvpn, nodeVersion) { EngineBridge.vpnGateNodes(ctx) }
+ var nodes by remember { mutableStateOf<List<VpnGateNode>>(emptyList()) }
+ LaunchedEffect(settings.openvpn, nodeVersion) {
+     nodes = withContext(Dispatchers.IO) { EngineBridge.vpnGateNodes(ctx) }
+ }
```

一次 Go 调用 + 读盘 + 130 节点 JSON 解析 + 读 SharedPreferences，全在主线程，
而且正好在「刷新结束 `nodeVersion++`」时触发 —— 也就是日志最忙的时刻。

## 顺带：刷新不会再永远停着

抓取要经隧道打 vpngate，外部分类源还各有 20–25s 预算，正常 20–60s。
加了 `withTimeoutOrNull(180s)`：超过三分钟就中止并把按钮放回来，日志写
「刷新超时（180 秒）：已中止本次刷新，可稍后重试或换个出口再刷」。

## 验收

装 0.2.131 → 打开设置 → OpenVPN 出口弹层：

- 列表出现速度正常（不再是打开就卡）；
- 点「刷新」后界面仍可滚动、可点「停止」；
- 若网络确实不通，3 分钟后按钮自动复位并给出超时说明。

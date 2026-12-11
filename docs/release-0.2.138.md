# 0.2.138 · 泄漏熔断改成持续监控（这次它真的漏了）

## 真机（2026-12-11 08:2x，0.2.137）

这一次是**最坏的一种结果**：界面报「已连接」，实际走的是用户家里的宽带。

```
[tunnel] 中继 jp-60.108.9.205-1465 预热通过（第 1 个候选先到）
[engine] 出口 IP 已补全：116.18.91.65 (CN) · Chinanet GD · AS4134 · 家宽
[vpn]    出口实测速度 ≈1.5 MB/s（JP家宽26）
```

节点是日本（60.108.9.205 / SoftBank 段），出口却是**中国电信广东** —— 真实出口 IP。
而 0.2.135 的熔断**没有触发**。

## 为什么没触发

0.2.135 的检查只在连接流程里查一次：

```kotlin
val leak = EngineBridge.state.value.egressLeak
if (leak.isNotEmpty()) { 断开 }
```

而 `egressLeak` 是**异步**写入的（`markNativeEgressReady` 里查完出口信息才写），
查的那一刻通常还是空字符串。结果：检查通过 → 继续连接 → 几秒后泄漏被写入 → 没人再看它。

## 改法：订阅状态流，出现即断

```kotlin
leakWatchJob = cleanupScope.launch {
    EngineBridge.state.collect { st ->
        if (st.state == "connected" && st.egressLeak.isNotEmpty()) {
            note("出口校验失败，已断熔（持续监控）：${st.egressLeak}")
            teardownAfterFailure("出口回退…已断开连接")
        }
    }
}
```

连接成功时启动，随服务作用域结束。同步那一次检查仍保留。

## 同一份日志里的另外两条

1. **`warp-base` 握手一直失败**：`Handshake did not complete after 5 seconds, retrying (try 2) … (try 18)`，
   同时反复 `awg: transport packet lined up with another msg type` —— 这才是「OpenVPN 起不来 /
   起来了数据不通」的直接原因。下一步要动的是 **awg 参数**（junk/i1 与端点不匹配）和前置选点。
2. **并行预热与数据面校验都生效**：`预热通过（第 1 个候选先到）`、
   `握手成功但数据不通（ip-api: HTTP 502；cdn-cgi/trace: EOF）` 被正确拦下。

## 验收

若再出现「节点 JP、出口 CN」，日志必须是：

```
[vpn] 出口校验失败，已断熔（持续监控）：出口 IP 116.18.91.65 与节点 60.108.9.205 不一致…
[vpn] 出口回退（…）：为避免暴露真实出口，已断开连接
```

而不是安静地继续跑。

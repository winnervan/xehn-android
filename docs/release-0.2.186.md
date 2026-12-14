# 0.2.186 发布说明

> 一句话：**「delay 检测自己报错」被当成了「节点死」的证据。**
> 它其实是「探测废了」，正是 0.2.174 那条复核要救的形状 —— 现在它会去复核。

---

## 1. 0.2.185 那份日志里被误读的一行

```text
[tunnel] OpenVPN 出口：中继 jp-133.32.180.119-5642 未能起来
         （出口在 8s 内没能开始转发: An error occurred in the delay test → https://1.1.1.1/cdn-cgi/trace）
[tunnel] OpenVPN 出口：中继 jp-118.240.250.95-1343 未能起来（出口在 8s 内没能开始转发: Timeout）
[tunnel] OpenVPN 出口：中继 jp-160.86.192.75-1195 未能起来（出口在 8s 内没能开始转发: Timeout）
[tunnel] 并行预热全灭，且本轮没有任何出口完成过握手：跳过 mixed-port 复核
[diag]   连接结束（成功=false） … 耗时=28.5s
```

`An error occurred in the delay test` 是 mihomo 的 REST 层在说「**这次探测没做成**」，
和 `Timeout`（探到了、没转发）是两件事。0.2.181 的门判只认「握手过」，于是这种
「探测本身废了」的轮次被一起跳过 —— 恰好把 0.2.174 想救的那类重新扔掉了。

同一份日志也留了正面证据：复核真的能救回来 ——
`OpenVPN 出口已开始转发（…，第 3 次探测，19s）` → `mixed-port 复核通过…（delay 接口误判）`。

## 2. 这一版改什么

`egressMixedPortConfirmAllowed` 增加第三个信号：

```go
func egressMixedPortConfirmAllowed(knowsEvidence, sawHandshake, delayBroken bool) bool {
	if !knowsEvidence { return true }        // 订阅模式：保持 0.2.174 旧行为
	return sawHandshake || delayBroken        // 握手过 / 探测本身报错 → 都值得复核
}
func openvpnDelayBroken(msg string) bool     // 认 "An error occurred in the delay test"
```

并配一条纯函数：`openvpnDelayBroken` 只认那一句，`Timeout`、`AUTH_FAILED` 都不算。

跳过时的说明也改了口径：

```text
并行预热全灭，且本轮没有任何出口完成过握手、delay 检测也没报错：
跳过 mixed-port 复核（0.2.174 的复核只救「链路其实在转发、只是探测测不出」）
```

## 3. 硬门禁

| 用例 | 守什么 |
|---|---|
| `TestEgressMixedPortConfirmGate` | 六个组合：无观察口/已握手/delay 报错 → 做；都没握上且 delay 正常 → 跳过 |
| `TestOpenVPNDelayBrokenDetector` | 只认 `An error occurred in the delay test`；`Timeout`、`AUTH_FAILED` 不许误认 |

## 4. 下一份日志要看

1. 出现 `An error occurred in the delay test` 的轮次，应当照做 mixed-port 复核，
   而不是打「跳过 mixed-port 复核」；
2. 纯 `Timeout` 全灭轮仍然跳过（这条收益保留：51.5s → 27.5s）；
3. 复核真的成功时要打 `mixed-port 复核通过：中继 … 其实在转发（delay 接口误判）`。

## 5. 还没解决的（按优先级）

1. **失败轮仍可能 90.7s**（0.2.185 第 3 个节点）：前置一直 flap（自愈 5 次）+ 20s 窗口
   + mixed-port 复核 17s 叠加。下次该给「整轮」设一个总预算，而不是每个阶段各自等；
2. **JP 家宽批量「握手完成但不转发」**：correctness 已经靠复核兜住，代价是一个窗口；
3. `AUTH_FAILED` 在用户流量路径上仍只是噪音，没进失败记忆；
4. `[warp] … 上游吞吐测不出来，按可用处理` 紧接着 `前置交接后数据面未通`：测不出来应加分而不是减分；
5. APK 94MB 瘦身；家宽白名单持久化；MASQUE 兜底。

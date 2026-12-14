# 0.2.185 发布说明

> 一句话：**判据早就在，缺的是「判死之后通知谁」。** 连着的会话里前置端点判死，
> 现在会打上 NeedRecover 让看门狗重连，而不是让用户对着「已连接」自己点断开。

---

## 1. 0.2.184 那份日志里最重要的一段

```text
[diag]   连接结束（成功=true） … 耗时=53.7s
[vpn]    系统 VPN 已建好、连接仍在进行中
[tunnel] [front] 内核自报前置重握手（第 6 次）：… Handshake did not complete after 5 seconds, retrying (try 11)
[tunnel] [front] 前置重握手 6 次（阈值 6）：这条会话已失效，摘掉端点 8.6.112.224:2408，下次不再优先选它
[vpn]    测速流中断：Unable to resolve host "speed.cloudflare.com": No address associated with hostname   ×6
[selfcheck] 隧道测速失败原因：proof.ovh.net → …lookup proof.ovh.net: i/o timeout（DNS：宿主栈解析域名超时…）
[selfcheck] ep=8.6.112.224:2408 … tunnel=n/a verdict=tunnel_unreachable
[tunnel] [front] 内核自报前置重握手（第 11 次）：… retrying (try 16)
```

判据完全正确（6 次都是 `Handshake did not complete`、中间没有任何应答销账），
端点也被摘了 —— 但**用户此刻看到的仍是「已连接」**，DNS 全挂、什么都打不开，
只能自己点断开重连。

同一份日志里还有一次对照：`mixed-port 复核通过：中继 jp-131.147.221.99-1195
其实在转发（delay 接口误判）`（49.0s 连上）—— 说明 0.2.181 的门判在正常工作，
它没有把这个真正的误判挡住。

## 2. 这一版改什么：判死之后有人接

```go
// engine.go：backend 一建好就装上
wb.setFrontDeadHook(func(endpoint string, flaps int) {
	if !frontDeadShouldRecover(snap.State, snap.VPN) { return }
	e.sess.logf("[engine] 前置端点 %s 已判死（重握手 %d 次且无应答）："+
		"这条已连接的会话不再转发，触发自动重连", endpoint, flaps)
	e.sess.markNeedsRecover()
})
```

`frontDeadShouldRecover(state, vpn)` 是纯函数，只在 `connected && VPN` 时为真：

| 状态 | 重连？ | 为什么 |
|---|---|---|
| `connected` + VPN 已起 | **是** | 用户正在用一条不转发的链路 |
| `connecting` | 否 | 本轮自己会换端点重来，叠加重连会打乱时序 |
| `stopping` / `idle` / `error` | 否 | 没有可救的会话 |
| VPN 没起 | 否 | 此时「已连接」本身就是假的 |

链路本身：`摘掉端点` 之后紧接着 `b.notifyFrontDead(ep, flaps)` → backend 的
`onFrontDead` → Engine 的闭包 → `markNeedsRecover()`，和「出口长时间无数据」
走的是同一条重连通道。

## 3. 硬门禁

| 用例 | 守什么 |
|---|---|
| `TestFrontDeadShouldRecover` | connected+VPN 才重连；connecting/stopping/idle/error/VPN 未起都不重连 |

## 4. 下一份日志要看的三行

1. 已连接状态下前置判死时，应出现
   `[engine] 前置端点 X 已判死（重握手 N 次且无应答）：这条已连接的会话不再转发，触发自动重连`，
   紧接着是 `[vpn] 出口长时间无数据，自动重连（第 N 次）` 或断开重连；
2. `connecting` 阶段的前置重来**不该**出现这行（避免双重重连）；
3. 判死口径不变：只有 `Handshake did not complete` 计数、应答仍会销账。

## 5. 还没解决的（按优先级）

1. **这些 JP 家宽节点批量「握手完成但不转发」**：本份日志 3 次连接里 2 次靠
   mixed-port 复核才救回来（49.0s、19s 才转发），delay 接口对它们的判死不可信 ——
   现在复核已经是默认兜底，但代价是一个窗口；
2. `AUTH_FAILED` 在用户流量路径上仍只是噪音（`dial 订阅出口 … www.google.com:443`），
   没进失败记忆；
3. `[warp] … 上游吞吐测不出来，按可用处理` 之后紧接着 `前置交接后数据面未通`：
   测不出来时应当加分而不是减分；
4. APK 94MB 瘦身；家宽白名单持久化；MASQUE 兜底。

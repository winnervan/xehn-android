# 0.2.182 发布说明

> 一句话：**0.2.181 的判据命中：全灭且无握手的轮次 51.5s → 27.5s，下一个节点 10.2s 连上。**
> 这轮暴露的是另一处假失败：**同一条连接，第 2 秒判「隧道不通」，第 30 秒量到 1.9 MB/s。**

---

## 1. 0.2.181 判据：命中

```text
[tunnel] OpenVPN 出口：中继 jp-118.240.250.95-1343 未能起来（20s… Timeout → https://8.8.8.8/）
[tunnel] OpenVPN 出口：中继 jp-133.32.173.168-6166 未能起来（20s… Timeout → https://8.8.8.8/）
[tunnel] OpenVPN 出口：中继 jp-160.86.192.75-1507 未能起来（20s… Timeout → https://8.8.8.8/）
[tunnel] 并行预热全灭，且本轮没有任何出口完成过握手：跳过 mixed-port 复核（0.2.174 的复核只救「握手成功但 delay 测不出」）
[diag]   连接结束（成功=false） … 耗时=27.5s          ← 上一版同样的形状是 51.5s
[vpn]    这个节点没连上，换下一个…
[diag]   连接结束（成功=true） … 耗时=10.2s
```

同一轮里也确认了**正常形状仍然照做复核**：`[OpenVPN](openvpn-exit) handshake complete`
出现在预热通过之前，没有触发「跳过」那行 —— 判据没有误伤。

## 2. 新暴露的假失败：自检跑在「DNS 还没切进来」的那两秒

```text
[diag]   连接结束（成功=true） … 耗时=8.9s
[selfcheck] DNS 自诊跳过：1.1.1.1:443（字面 IP，不吃 DNS）此刻都不通，链路已停或没在转发
[vpn] 测速流中断：Unable to resolve host "speed.cloudflare.com": No address associated with hostname   ×6
[selfcheck] 隧道测速失败原因：proof.ovh.net → …lookup proof.ovh.net: i/o timeout（DNS：宿主栈解析域名超时…）
[selfcheck] ep=8.6.112.173:2408 proto=awg egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
[vpn] 出口测速没拿到数据（DNS 或测速端点不可达），本次不换点
[vpn] 出口实测速度 ≈1.9 MB/s（JP家宽40）        ← 同一条连接，几十秒后
[selfcheck] … egress=1926KB/s tunnel=3315KB/s verdict=ok
```

`selfcheckDelay` 还是 8 秒（必读 §7 第 4 条，从 0.2.176 起一直被别的事挤掉），
而连接 **8.9s 才成功**，自检几乎是「刚连上就在第 2 秒开测」：那时宿主栈的解析器
还在切进隧道，`lookup … i/o timeout` 是「问不到名字」，不是「隧道不转发」。
0.2.177 加的那道守卫（先拨字面 IP `1.1.1.1:443`，不通就跳过 DNS 自诊）这次**自己
也跳过了**——它已经在提示「此刻链路还没起来」，可判据没跟上。

## 3. 这一版改什么

```go
selfcheckDelay      = 8s → 15s   // 首包 + DNS 切换 + TLS 慢启动都过去
selfcheckRetryDelay = 6s         // 首测被 DNS 拖住时等的那一拍
```

`runSelfcheck` 里：

```go
tunnelBps, tunnelWhy := warp.ProbeSystemTunnelBpsWithReason(ctx, 4)
if tunnelBps <= 0 && selfcheckRetryWorth(tunnelWhy) {
	e.sess.logf("[selfcheck] 首测没拿到数据，原因是宿主栈 DNS 还没切进隧道（刚连上）：" +
		"6 秒后重测一次，本轮先不下判据")
	sleep(6s); 再测一次
}
```

`selfcheckRetryWorth` 是纯函数，只认 **DNS 形状**的失败：

| 原因 | 重测？ | 为什么 |
|---|---|---|
| `lookup proof.ovh.net: i/o timeout` | 是 | 宿主栈解析器还没切进隧道 |
| `No address associated with hostname` | 是 | 同上（fake-ip 还没接住） |
| `dial tcp 1.1.1.1:443: i/o timeout` | **否** | 字面 IP 拨不通 = 隧道真没转发，重测只会把正确结论推后 18 秒 |
| TLS 握手失败 | 否 | 与 DNS 无关 |

## 4. 硬门禁（CI 显式 `-run`，现有 `TestSelfcheck` 前缀已覆盖两个新用例）

| 用例 | 守什么 |
|---|---|
| `TestSelfcheckRetryWorth` | DNS 形状重测、字面 IP 不通不重测、TLS 失败不重测 |
| `TestSelfcheckDelayIsLongEnough` | `selfcheckDelay ≥ 15s`、`selfcheckRetryDelay` 在 (0,15s] |

## 5. 下一份日志要看的三行

1. 连接成功后第一条 `[selfcheck]` 应出现在 15s 之后，不再紧跟 `连接结束`；
2. 若仍出现 `首测没拿到数据，原因是宿主栈 DNS 还没切进隧道…6 秒后重测一次`，
   紧随其后应当是正常的速度数字，而**不是** `verdict=tunnel_unreachable`；
3. 真不通时仍然要判 `tunnel_unreachable`（字面 IP 拨不通那种），这条不许被这一版抹平。

## 6. 还没解决的（按优先级）

1. **`AUTH_FAILED` 重复登录**：本轮又出现（`42.81.252.154:23861`），三条并行预热
   同源并发登录的老问题；
2. **出口中继「上一轮死、下一轮活」**：`jp-160.86.192.75-1507` 这轮在 20s 满窗全灭，
   下一轮作为 `openvpn-exit~2` 预热通过 —— 与 0.2.169 修过的「前置抖动」同形状；
3. 50~60s 的连通时间仍有水分：本轮 27.5s + 10.2s、8.9s + 11.0s，好的时候 8.9s；
4. APK 94MB 瘦身；家宽白名单持久化；MASQUE 兜底。

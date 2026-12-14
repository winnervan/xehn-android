# 0.2.191 发布说明

> 一句话：**测速不许踢掉正在用的出口；地板是优化项，不是「连不上」的理由；
> 主测速源 429 时两条路径都要换源。**

依据是 0.2.190 的整份真机日志（325 KB）。链路本身没问题（多次
`egress=1.0–1.7 MB/s`、`verdict=ok`，mixed-port 复核照常救回），
但里面有三处**自己给自己加的时间/会话成本**。

---

## 1. 测速不再对「当前出口」二次握手（本版最大的一条）

真机原文（同一个会话里三件事挨着出现）：

```text
[probe] [测速] 注意：正在测的节点「jp-133.32.232.145-3937」就是当前 OpenVPN 出口
        —— 这一步会用同一份证书再握手一次，可能踢掉正在用的会话
…
[tunnel] [mihomo] [OpenVPN](openvpn-exit) error reading packet from OpenVPN link: EOF
[tunnel] [出口] 内核自报出口 openvpn-exit（节点 jp-133.32.232.145-3937）已停止收包：10m0s 内不再选它
[tunnel] [mihomo] [OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m46s
…
[tunnel] [出口] openvpn-exit~1（节点 jp-49.96.83.55-53878）已停止收包：10m0s 内不再选它
[tunnel] [出口] openvpn-exit~2（节点 jp-133.32.232.145-3937）已停止收包：10m0s 内不再选它
```

三条候选（正好是出口组的三条）先后 EOF / ping-restart，全部进 10 分钟死亡
记忆。用户什么都没做错，只是点了「测速」。

0.2.165 起这里一直只记日志（「先取证再动手」），现在证据够了：
`warpbackend.go` 新增纯函数

```go
func probeSkipLiveIDs(ids []string, isLive func(string) bool) (keep, skipped []string)
```

`TestOpenVPNNodes` 一进来就按它把当前出口摘掉，并落一行说明：

```text
[tunnel] 当前出口的 3 个节点本轮不测（同一份证书二次登录会踢掉正在用的会话）：…
```

全被跳过不是错误：如实说清「剩下的都是当前出口 —— 先断开或换一个出口再测」，
返回空结果（不把「没测」显示成「测速失败」）。

代价很小：这几条正在用的节点，速度已经在 `[vpn] 出口实测速度 ≈N MB/s` 里有读数，
节点列表里的旧实测也留着；收益是一条 1.4 MB/s 的会话不会被打断。

## 2. 上游速度地板不再把连接拖到 100 秒

真机原文（Psiphon 模式，两次连接）：

```text
[vpn]    连接中…已等待 50s
[tunnel] 8.6.112.229:2408 上游实测 ≈920 KB/s（低于 1464 KB/s 地板），换下一个端点…
[tunnel] 8.35.211.42:2408 上游实测 ≈351 KB/s（低于 1464 KB/s 地板），换下一个端点…
[diag]   连接结束（成功=true）fd=173 goroutines=94 耗时=112.0s
```

另一轮同样是 `109.2s`。60 秒预算烧掉大半，还在为「更快的端点」抽奖。

地板（`Options.MinSpeedBps`）存在的意义是「连上之后别太慢」，**不是**「连不上
的理由」：链路一直拉不起来，「慢」和「不慢」都没有意义。

`warp/session.go` 新增纯函数：

```go
func speedFloorRelaxed(elapsed, budget time.Duration) bool
// 过了预算 2/3（且至少 20s）→ true：放弃地板，用眼前这个已通过出口验证的端点
```

预算很短（< 30s）时永远不放宽 —— 那种预算本来就扫不到「遍试候选」这一步。

放宽后日志那一行变成：

```text
[tunnel] 8.6.112.229:2408 上游实测 ≈920 KB/s（低于 1464 KB/s 地板），
         但已经等了 47s：先拉起链路，不再为更快的端点继续抽奖
```

「没达标也记账」（`OnVerified`）的行为保持不变：这些端点下一轮照样排在最前。

## 3. HTTP 429 换源不再只在订阅路径生效

真机原文（WARP 直连路径，`multiURL=false`）：

```text
[probe] 握手测试 90/131：us-89.187.173.169-80 握手成功 2970ms · 速度未测
        （没有收到数据（状态: HTTP 429））（12.6s）
```

这类节点**能握手**，只是被 `speed.cloudflare.com` 限流。备用测速源
（`proof.ovh.net` / `cachefly`）的回退逻辑早就有（0.2.170/171），但它是挂在
`multiURL` 上的 —— 于是 WARP 直连路径整段跳过。本轮 131 个节点里 18 个
「握手成功 · 速度未测」，每个白丢一个 12–20s 窗口，排序也拿不到它们的速度。

`warp/openvpn.go`：`if multiURL && shouldFallbackSpeedSource(note)` →
`if shouldFallbackSpeedSource(note)`。

回退判据一个字没改（仍然只在「对面答了但拒了」——429 / HTTP 错误 / 首字节超时
——时才换源；TCP 都不通的纯超时不换，换了也是白烧）。

## 4. 硬门禁

| 用例 | 守什么 |
|---|---|
| `TestProbeSkipLiveIDs` | 当前出口的节点必须被摘出名册，非出口节点顺序不变，全跳过不炸 |
| `TestSpeedFloorRelaxed` | 60s/90s 预算的 2/3 时点；短预算不放宽；预算为 0 不判 |
| `TestSpeedFloorRelaxIsWiredIntoSelection` | 放宽判定必须接进端点选择，且排在「换下一个端点」之前 |
| `TestSpeedFallbackNotGatedByMultiURL` | 429 换源不许再挂在 `multiURL` 上；纯超时仍不换源 |

三条都已加进 `ci.yml` 的显式 `-run` 清单（不在清单里的用例等于没跑）。

## 5. 没做的

- **`AUTH_FAILED` 的批量冷却**：本轮 131 个节点里 12 次，每次 3.1–4.8s。
  查了代码，`probeOpenVPNHandshakeWith` 里 `Handshake` 返回即结束、没有重试，
  这 3–4s 是「TCP+TLS 建好 → 服务端回 AUTH_FAILED」的固有时间，不是白等；
  真正的白等是上面的 429（12–20s）。等有更多样本再动。
- **`brunhild.challenges.cloudflare.com` 的 `dns resolve failed`**：属用户流量
  路径上的 Cloudflare 挑战域名，`dns-hijack`/fake-ip 之外的特例兜底需要先拿到
  「它到底走的哪条规则」，现在只有结果没有证据，不在这一版猜。

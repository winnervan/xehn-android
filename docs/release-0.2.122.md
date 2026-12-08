# 0.2.122 · 有出口时，自检别拿前置当基线

## 真机证据（2026-12-09 06:5x，0.2.121）

```
[tunnel] [warp] 8.6.112.142:2408 上游实测 ≈10361 KB/s，达标
[tunnel] 内核用 tun fd 171（dup 自 179，避免 fdsan 双主导致闪退）
[tunnel] OpenVPN 出口已开始转发（jp-103.152.178.63-443，第 2 次探测，11s，868ms）
[engine] 出口 IP 已补全：103.152.178.63 (JP) · AS38074 SDCC Japan-West Area
[vpn] 出口实测速度 ≈263 KB/s（JP家宽01）
[selfcheck] ep=8.6.112.142:2408 proto=awg upstream=10361KB/s tunnel=249KB/s verdict=forward_slow
```

## 判据错在哪

`upperstream=10361 KB/s` 是 **WARP 前置**的速度；隧道里走的是
「WARP → JP 节点」，那个节点自己只有 **263 KB/s**。拿前置去比隧道，
自然得出「本机转发慢、换节点无效」—— 正好把结论说反了：这条链的瓶颈就是出口
节点，换节点/换国家才是正解。

## 改法

1. `Snapshot.EgressBps`：出口自己量到的吞吐（字节/秒）。由 Kotlin 侧的
   `WarpVpnService` 在 `[vpn] 出口实测速度` 之后调 `Engine.SetEgressSpeed(bps)` 回传；
2. `selfcheckVerdict(upstream, tunnel, egress)`：
   - `egress > 0` 且 `tunnel ≥ 2/3·egress` → **`egress_limited`**（出口节点到顶了）
   - `egress > 0` 且隧道明显低于出口 → `forward_slow`（这才是本机转发段）
   - `egress == 0` → 仍然走原来那三条判据（纯 WARP）
3. 首页胶囊新增 `出口节点慢·换节点`（黄色）。

## 测试

`TestSelfcheckVerdict` 增加两格，直接用真机数字钉住：

| upstream | tunnel | egress | 期望 |
|---|---|---|---|
| 10361 | 249 | 263 | `egress_limited` |
| 10361 | 200 | 5120 | `forward_slow` |

## 顺带记一笔

同一份日志里 608 条 `[tunnel]` 行，多数是 mihomo 经出口拨国内 IP 的
`context deadline exceeded`（`10.211.2.17:xxxxx->14.116.x.x:80`）。那是全局分流 +
国外出口的正常后果，但把日志刷满了、还触发限流。下一步该做的是**日志分级**：
`[mihomo]` 的逐连接失败只在 `-v` 模式输出。

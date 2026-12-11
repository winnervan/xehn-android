# 0.2.157 · 前置「握手成功但不转发」：别拿三个中继的 32 秒去试错

## 0.2.156 的真机日志（用户 2026-12-12 05:5x）

**好消息**：0.2.155 里那条每次都出现的「连上后 2–4 秒被整份替换」确实是最后一跳

```
[engine] 出口 IP 已补全：150.147.92.96 (JP) · Sony Network Communications · 共享代理
[tunnel] [mihomo] Closing outdated proxy [openvpn-exit~2] … [warp-base]
[tunnel] [mihomo] [WG](warp-base) Device closing … Device closed
[vpn] 出口实测速度 ≈2.2 MB/s（JP家宽01）
[selfcheck] … egress=2295KB/s tunnel=4031KB/s verdict=ok
```

关掉的**是上一轮留下的旧实例**，不是这一轮刚验证过的那条：关完之后测速照样跑出
2.2–3.4 MB/s、`selfcheck verdict=ok`。所以那串 `Closing outdated proxy` 根本不是
「有人在连上后重配」，而是 mihomo 的 `autoCloseProxyAdapter`：

```go
// adapter/outbound/base.go:401
func (p *autoCloseProxyAdapter) Close() error {
	p.closeOnce.Do(func() {
		log.Debugln("Closing outdated proxy [%s]", p.Name())
		…
```

它靠 `runtime.SetFinalizer` 收尾 —— 上一轮的适配器变成垃圾后，**GC 什么时候跑，
它就什么时候打这行**，于是它总是出现在「连上之后」这种分配最密集的时刻。日志里
从来没有出现过 `[内核] … 整份替换`，正是因为**根本没有第二次 `subout.Start`**。

0.2.155/0.2.156 加的去重与保护期因此是「保险」而不是「解药」：它们不改变现在的
行为，只是把将来真有人热重配时那条路堵住（并且 `mustKeep` 保证它会留下证据）。

## 真正还在伤害用户的，是「首轮三个中继一起 Timeout」

同一份日志里失败的那一轮（0.2.156）：

```
[tunnel] [warp] 8.6.112.38:2408 握手成功，验证出口…
[tunnel] [warp] 8.6.112.38:2408 上游实测 ≈11137 KB/s，达标
[tunnel] [mihomo] [WG](warp-base) peer(bmXO…fgyo) - Sent keepalive
[tunnel] [mihomo] [WG](warp-base) peer(bmXO…fgyo) - Retrying handshake because we stopped hearing back after 15 seconds
[tunnel] OpenVPN 出口：中继 jp-221.112.188.5-1691 未能起来（出口在 32s 内没能开始转发: Timeout）
[tunnel] OpenVPN 出口：中继 jp-150.147.92.96-1479 未能起来（… Timeout）
[tunnel] OpenVPN 出口：中继 jp-183.76.241.248-1219 未能起来（… Timeout）
[diag] 连接结束（成功=false）耗时=44.0s
```

要点：**前置与本引擎的握手是成功的**（我们自己的 netstack 还量到 11 MB/s），
但交接给内核之后，keepalive 发出去、对端 15 秒一个字节都没回 —— 这条 UDP 会话
（Cloudflare 任播，握手与后续包可能落到不同边缘）实际是坏的。40 秒后它自己重
握手又通了（同一轮里 `[OpenVPN](openvpn-exit~2) handshake complete` 姗姗来迟），
可三个中继的 32 秒窗口已经各自烧完。

## 这一版：交接后先用内核自己敲一下前置

`startNativeWARPOpenVPNKernel` 在 `waitController` 之后、出口预热之前加一步：

```go
if warpBase != nil {
    if perr := probeWarpBaseDataPlane(apiPort, report); perr != nil {
        return apiPort, mixedPort, perr
    }
}
```

`probeWarpBaseDataPlane` = 3 次 `/proxies/warp-base/delay?url=https://1.1.1.1/cdn-cgi/trace`
（字面 IP，不碰 DNS），单次 2.5 秒。全部失败才判「前置不转发」。

为什么必须让**内核**去拨：本进程在隧道内，自己发请求测的是「整条链路」，证明不了
内核里那条 `wireguard` 出站在转发。只有 `/proxies/{name}/delay` 走的是真出站。

判死之后不是整次连接失败，而是**换端点重来**（`frontHandoffTries = 2`）：

- 失败的那条端点从「已验证」里摘掉（`forgetVerifiedEndpoint` / `forgetEndpointIf`），
  下一轮 `warp.Dial` 自然排到另一个已验证端点；
- 中继候选/配置不变，用户无感；
- 只有 `errors.Is(err, errWarpBaseNoDataPlane)` 才重试；tun fd 失效、配置渲染失败、
  中继全挂这些换端点也没用的失败，直接返回。

预算算得很紧：探测总 7.5 秒 < 出口预热窗口 32 秒；最坏情况（两次）也在 90 秒内。

## 用例（已进 CI 硬门禁）

- `TestWarpBaseNoDataPlaneIsDistinguishable`：`errors.Is` 在本层与再包一层之后都必须
  认得（不然调用链上多包一层就丢掉重试能力）；反过来，随便一个错误也不能被当成
  「前置不转发」—— 那会无脑换端点、掩盖真因。顺带钉住 `subout.WarpBaseName` 里
  不能有空格或 `/`（REST 路径会被转义/截断，等于永远探测失败）。
- `TestFrontProbeBudget`：单次 1–6 秒、总预算必须**小于**出口预热窗口 32 秒、
  重试次数 ≥ 2、最坏总时长 ≤ 90 秒。

## 下一份日志要看什么

成功连接里应该出现：

```
[tunnel] 前置交接后数据面已通：123 ms（第 1/3 次）
```

如果出现 `前置交接后数据面未通（第 1/3 次）… 换端点重来` 并第二次就通了，说明
这条路生效，用户也不用等 40 秒。如果两次都不通，那就是 Cloudflare 这一侧整体
不可用（不是端点选择问题），下一步要动的是「换前置协议（awg → wg/masque）」。

## 仍未解

- `[OpenVPN](openvpn-exit) ping-restart timeout: no packet received for 1m47s`：
  备选中继闲着也会被 ping-restart（它本来就没通过），属于噪音，但要确认它不会
  把已经选中的 `openvpn-exit~2` 一起带走。
- `AUTH_FAILED` 偶尔出现在预热流里（部分 VPN Gate 节点的凭据过期），mihomo 自己
  会切下一个候选，暂不影响结果。

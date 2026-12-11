# 0.2.152 · 我们把刚验证通过的那条链路自己掐断了

## 好消息：0.2.151 的 tun race 修好了

真机（2026-12-11 20:5x，0.2.151）日志里 **一次 `系统 tun 已失效（bad file descriptor）`
都没有**，取而代之的是新加的那行解释：

```
[vpn] 系统 VPN 已建好、连接仍在进行中（不当作残留清理）
```

第二次尝试就连通了（44.3 s），出口 `138.64.86.41 (JP) · ASAHI · AS4685 · 共享代理`，
实测 ≈969 KB/s。

## 新问题：「握手成功但数据不通」有一半是我们自己的手

同一次日志里，第 1 轮三个候选的表现：

```
[OpenVPN](openvpn-exit~1) handshake complete: prefixes=[10.211.1.81/32] …
OpenVPN 出口：中继 jp-138.64.97.146-21635 预热通过（第 2 个候选先到）
[OpenVPN](openvpn-exit~1) OpenVPN link closed while reading packet:
    read udp [::]:52568: use of closed network connection: wait for soft reset
OpenVPN 出口：中继 jp-138.64.97.146-21635 握手成功但数据不通
    （trace(IP) …: EOF；ipinfo.io: EOF；ip-api: HTTP 502；cdn-cgi/trace: EOF）
```

第二行和第四行之间只差一次 `subout.CloseAllConnections(apiPort)`：
`DELETE /connections` 把**刚预热通过的那条 openvpn 长连接**一起断掉，链路进入
软重置，而数据面复核恰好落在重置窗口里 → 四个源全灭 → 健康中继被判死。

同一个中继 `jp-138.64.86.41` 在第二轮连接里（那时链路已经重建好）一路跑到
`出口 IP 已补全：138.64.86.41 (JP) · ASAHI`、969 KB/s。也就是说第 1 轮里
至少有一个被判死的中继根本不是死的。

这条教训仓库里早就有：`subfront_guard_test.go` 守着
`reselectFrontByBandwidth` 不许出现 `CloseAllConnections`，理由一模一样
（0.2.86 真机根因）。**同一条禁令这次被犯在 verify 路径上。**

## 改法

1. `verifyNativeOpenVPNEgress` 删掉切组之后那次 `CloseAllConnections`。
   出口组本身只影响**新建**连接，用户流量在验证成功之后才开始，没必要清。
2. `confirmEgressDataPlane` 从「一次性判死」改成**窗口内重试**：
   12 s 窗口 / 单次 4 s / 间隔 3 s，最多 4 次探测，成功即返回。
   链路正在软重置时只等它自己恢复，不重连、不切组。
   窗口用尽才走一次域名兜底（8 s），最后才判这条候选不通。
3. 预热探测的预算改成「首次 15 s，之后 7 s」：32 s 窗口原来只够跑两次，
   三个轮换目标里有一个根本没机会被试到；现在窗口能覆盖全部三个。
4. 新增 `TestEgressProbeVerifyNoReset`：源码级断言 `verifyNativeOpenVPNEgress`
   里不许出现 `subout.CloseAllConnections(`，同时**必须**还调用
   `confirmEgressDataPlane(`（不许用「怕误判」当借口不验数据面）。

## 未解（下一轮继续）

- `[mihomo] Closing outdated proxy [warp-base]` 在连上之后紧接着把整个 WG 设备关掉
  重建 —— 前置换实例会把已经建立的 openvpn 链路一起废掉（就是上一轮记的
  「升级式换配置」问题）。日志里它发生在「出口 IP 已补全」之后，所以这一次
  没有影响用户，但它每次连接都会发生一次。
- `warp-base` 反复 `Retrying handshake because we stopped hearing back after 15 seconds`，
  目前只是被动等超时/换端点。

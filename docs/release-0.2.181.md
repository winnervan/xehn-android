# 0.2.181 发布说明

> 一句话：**0.2.180 的三条判据全部在真机落地了（自愈行、销账小结、换端点清零都出现），
> 前置那条线可以收了。**
> 这一版转向新的最大成本：**51 秒的失败轮里，有 17 秒是在等一个「出口压根没握过手」的复核。**

---

## 1. 0.2.180 真机判读：三条判据全中

```text
[tunnel] [front] 重握手之后又收到握手应答（自愈）：重握手计数退回 0 次（累计已自愈 1 次，不计入会话失效）
[tunnel] [front] 前置小结：心跳 0/0 通（最长连续失败 0 次），内核自报重握手 1 次；另有 1 次重握手后自愈（已销账，不计）
[tunnel] [front] 换了前置端点（8.6.112.166:2408 → 8.6.112.162:2408）：重握手计数清零，新会话自己重新记账
```

- 自愈行出现、计数真的退回（`第 1 次` 之后退回 0）；
- 小结把「重握手 1 次 + 另有 1 次自愈」分开写，不再混为一谈；
- 换端点清零行出现，新端点从 `第 1 次` 重新数；
- 整份日志里**没有**再出现 `前置重握手 6 次（阈值 6）… 摘掉端点` —— 健康轮不再被摘。

顺带：`[selfcheck] … egress=2658KB/s tunnel=1847KB/s verdict=ok`（历史第二好），
`DNS 自诊判读：DNS 这条链正常`，`[出口] … 已停止收包 → 出口组已切到 openvpn-exit`。

## 2. 新的最大成本：两个 51 秒失败轮

```text
[tunnel] [front] 前置小结：心跳 4/4 通（最长连续失败 0 次），内核自报重握手 0 次
[tunnel] OpenVPN 出口：中继 jp-126.47.113.94-1982 未能起来（出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）
[tunnel] OpenVPN 出口：中继 jp-175.177.44.198-1836 未能起来（… Timeout → https://8.8.8.8/）
[tunnel] OpenVPN 出口：中继 jp-131.147.41.6-1195 未能起来（… Timeout → https://8.8.8.8/）
[tunnel] 并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
[tunnel] OpenVPN 出口握手中…（17s，第 3 次）
[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发 … 耗时=51.5s
```

关键：**这一整轮里一条 `handshake complete` 都没有**，`sent ping packet` 也没有。
出口压根没握上手 —— 也就是说 `/delay` 没有误判，mixed-port 复核只能再等 17 秒，
然后得出同一个结论。另一轮（51.2s）同样：全灭 → 复核 17s → 死，还夹着两次
`AUTH_FAILED`。

而 0.2.174 引入那次复核的依据，恰恰是相反的形状（见 `verifyNativeOpenVPNEgress` 旧注释）：

```text
[OpenVPN](openvpn-exit~1) handshake complete: prefixes=[10.211.1.241/32] …
[OpenVPN](openvpn-exit~1) sent ping packet after 10s idle
OpenVPN 出口：中继 jp-183.76.241.248-1219 未能起来（20s 内… Timeout → http://208.67.222.222/）
```

**握手成功 + 保活一直在发 + 三条 /delay 全超时 = delay 接口测不出，复核值得。**
握手一次都没成功 = 复核不值得。

## 3. 这一版改什么：复核要有握手证据

`openvpn_watch.go`：

```go
// 命中就算「出口真的活过」：
//   [OpenVPN](openvpn-exit~2) handshake complete: prefixes=[10.211.1.45/32] …
//   [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle
func openvpnHandshakeLine(line string) bool
func (w *openvpnWatch) everHandshook() bool
```

`egress_native_openvpn_connect.go`：

```go
func egressMixedPortConfirmAllowed(knowsEvidence, sawHandshake bool) bool {
	if !knowsEvidence {   // 订阅模式还没接观察器（必读 §7 第 5 条）→ 保持 0.2.174 旧行为
		return true
	}
	return sawHandshake
}
```

- 见过握手/保活 → 照旧做 mixed-port 复核（0.2.174 的能力一点没丢）；
- 一条都没握上 → 跳过，并打一行
  `并行预热全灭，且本轮没有任何出口完成过握手：跳过 mixed-port 复核（0.2.174 的复核只救「握手成功但 delay 测不出」）`；
- `verifyNativeOpenVPNEgress` 多收一个 `ow *openvpnWatch`：WARP+OpenVPN 路径传真的，
  订阅模式传 `nil`。

预期：这种失败轮 51.5s → ≈34s，且日志里能一眼分清「节点死」与「节点拒了我们」。

## 4. 硬门禁（CI 显式 `-run`，新增两个）

| 用例 | 守什么 |
|---|---|
| `TestEgressMixedPortConfirmGate` | 四种组合：无观察口照做、见过握手照做、一条都没握上跳过 |
| `TestOpenVPNWatchHandshakeEvidence` | `handshake complete` / `sent ping packet` 算证据；`ping-restart`、`Closing outdated proxy`、`Received handshake response` 不算；死亡行不许抹掉「曾经握过手」；nil 安全 |

## 5. 下一份日志要看的三行

1. 失败轮耗时：全灭且无握手的轮次应从 ≈51s 降到 ≈34s；
2. 出现 `跳过 mixed-port 复核（0.2.174 的复核只救…）` 时，同一轮里确实**没有**
   `[OpenVPN](…) handshake complete`；
3. 0.2.174 那种「握手成功但 delay 全超时」的形状仍然要**照做复核**并打
   `mixed-port 复核通过：中继 …（delay 接口误判）`。

## 6. 还没解决的（按优先级）

1. **`AUTH_FAILED` 的重复登录**（本轮 3 次、上一轮 3 次）：VPN Gate 对同源并发登录
   有限制，三条并行预热各自登录，撞上了就白等一个窗口；
2. **出口中继「上一轮死、下一轮活」**：`jp-160.86.192.75-1507` 在 51.2s 那轮全灭，
   在下一轮作为 `openvpn-exit~1` 预热通过 —— 与 0.2.169 修过的「前置抖动」同形状，
   这次轮到出口；
3. `forward_slow` / 低速度：本轮 `580/447`、`2658/1847`，好节点不缺，缺的是稳定选中它；
4. APK 94MB 瘦身；家宽白名单持久化；MASQUE 兜底。

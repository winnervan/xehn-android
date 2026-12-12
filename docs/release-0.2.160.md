# 0.2.160 · 中继死了要记住它

## 0.2.159 的五轮日志把根因彻底钉死了

同一份真机日志（2026-12-12 12:0x，五轮连接）里，下面三件事同时成立：

| 现象 | 数字 | 结论 |
| --- | --- | --- |
| `[protect] 出站 socket 排除出 VPN` | 五轮全是「失败 0」 | 自环进 tun 已排除 |
| `[front] 前置心跳 N：162/184/175 ms` | 有心跳的轮次 3/3 通 | 中继超时那一刻前置仍在转发 |
| `前置 8.6.112.xxx 交接后不转发 → 换端点重来` | 第 3、5 轮各命中一次 | 0.2.157 的端点探针有效 |

也就是说：**前置、protect、账号、MTU、端点探针全都没问题**，唯一变量是中继本身。
第 2 轮 `kr-220.125.128.62-1959` 与 `kr-61.75.20.102-37435` 两个中继一起 20/32 秒
Timeout，而换成 JP 后 10.4 秒就通 —— 这不是前置坏，是这两个 VPN Gate 志愿节点坏了。

## 但「坏」这件事以前只被记住了三分之一

`markOpenVPNFailed` 早就存在（10 分钟 TTL，`freshOpenVPNIDs` 会跳过），只是记的时机
不全：

| 中继的死法 | 以前 | 现在 |
| --- | --- | --- |
| 预热窗口内没转发 | 记 ✓ | 记 ✓ |
| 握手成功但 `confirmEgressDataPlane` 数据不通 | **只 report，不记** | 记 ✓ |
| 已连上、随后自己死掉（`ping-restart timeout`） | **完全没人管** | 记 ✓ |

第三种就是最伤用户的那一种：内核明明打了

```
[mihomo] [OpenVPN](openvpn-exit~1) ping-restart timeout: no packet received for 1m59s
```

说明这条出口**已经不再转发**，可下一次连接排序仍然把它排在前面 —— 于是又是一轮
「等 32 秒、全失败、换下一个」。

## 改法

### ① 从内核日志认死因（新文件 `engine/openvpn_watch.go`）

正则只认 `[OpenVPN](openvpn-exit[~N]) ping-restart timeout`：

- `openvpn-exit`、`openvpn-exit~1`、`openvpn-exit~2` 三种出口名都认（首选与两个备选）；
- `sent ping packet after 20s idle`（保活）、`handshake complete`（握手完成）、
  `Closing outdated proxy`（重载）**一律不算**——误认等于白丢一个健康候选。

内核只知道自己在拨哪条出口，不知道 VPN Gate 的节点 ID；映射只有渲染配置那一刻知道，
所以 `ow.bind(cands)` 在候选渲染之后调用一次（`AltName(i)` ↔ `NodeIDs[i]`）。
**对不上节点时只报不记**（日志里会写「还没对上节点」），绝不因为映射没建立就误删候选。

命中后同一条出口**只记一次**，并打一行：

```
[出口] 内核自报出口 openvpn-exit~1（节点 kr-61.75.20.102-37435）已停止收包：10m0s 内不再选它
```

### ② 握手成功但不转发也要记

`verifyNativeOpenVPNEgress` 里 `confirmEgressDataPlane` 失败的分支以前只 `report` 然后
`continue`。现在同样 `markOpenVPNFailed(r.node)`——真机第 2 轮那两个 KR 中继正是这么
「握手成功、数据不通」的，可下一轮排序又排回前面。

### ③ 预热窗口 32s → 20s

依据是真机所有**成功**轮次：从开始连接到「中继预热通过」最慢 15.7s，中继自己那一段
通常 <10s；而所有「32s 内没能开始转发」的中继，换掉之后再也没通过过。多出来的 12 秒
没有救活任何一条中继，只是让失败轮多等 12 秒、并推迟「换下一个节点」。

并行预热（0.2.137）之后窗口就是整轮的总等待上限（候选同时跑），所以缩窗直接省在用户
身上：失败轮 39.5s → ≈27s。

## 用例（进 CI 硬门禁，根包）

- `TestOpenVPNDedLineDetector`：三种出口名的死亡行都要认出并取对名字；保活/握手完成/
  重载/预热通过/**空行**一律不许误认。
- `TestOpenVPNWatchMarksOnce`：映射没建立时**只报不记**；`bind` 之后 `~1` 记 `nodeB`、
  首选记 `nodeA`；同一条出口重复死亡**只记一次**；记录行必须写清节点与后果
  （「不再选它」）；保活日志不许产生记录。

## 下一份日志要看什么

1. `跳过 N 个最近失败过的节点（10m0s 内不重试）` —— 失败记忆真的在起作用；
2. `[出口] 内核自报出口 … 已停止收包` —— 已连上的中继死掉时不再只是噪音；
3. 失败轮总耗时（应从 ≈39.5s 降到 ≈27s 以内）；
4. `[front] 前置小结` 仍应是「心跳全通」——如果它开始失败，那才是前置真的出事了。

## 还没做

- 订阅模式那条路（`warpbackend.go:2870`）还没接这个观察器：它同样会用
  `verifyNativeOpenVPNEgress`，但日志钩子在 `engine.go`，另开一刀更安全。
- 出口 `[selfcheck] verdict=forward_slow`（egress 689–840 KB/s，tunnel 62–272 KB/s）
  仍在：瓶颈在本机转发段（gVisor + 双跳），与中继无关，下一步单独查。
- MASQUE 回落（pin 过期、`sendmsg: operation not permitted`）、APK 94 MB 瘦身、
  订阅模式真机验证。

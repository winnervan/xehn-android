# 0.2.165 发布说明

> 一句话：**出口被内核判死时，当场切到还活着的备选出口**，而不是让用户对着
> 一条 `ping-restart timeout` 的死链路段续 1 分多钟。

## 1. 上一版（0.2.164）真机结果：误判修好了

出口回退误判这一条彻底解决：**两次连接都没再断熔**，用户能正常用。

```text
# 第 1 轮：节点 131.147.221.99，实际出口 126.15.45.144（JP · SOFTBANK · 家宽）
[engine] 出口 IP 已补全：126.15.45.144 (JP) · SOFTBANK Corp · AS17676 · 家宽
[vpn] 出口实测速度 ≈488 KB/s（JP家宽21）
[selfcheck] egress=488KB/s tunnel=461KB/s verdict=egress_limited

# 第 2 轮：节点 61.75.20.102，实际出口 125.131.224.62（KR · 共享代理）
[engine] 出口 IP 已补全：125.131.224.62 (KR) · Sudogwongangnambonbujang · AS4766 · 共享代理
```

两轮的出口 IP 和节点 IP **完全不在同一段**，但同国家 —— 新判据按「同国不同段
= 正常（NAT/多出口）」放行，没有一次 `出口校验失败，已断熔`。

同时确认 0.2.161 的免限流白名单生效了，`[出口]` 行终于能看见：

```text
[tunnel] [出口] 内核自报出口 openvpn-exit~2（节点 kr-125.131.224.62-1771）已停止收包：10m0s 内不再选它
```

## 2. 这一版修的是「死链路还挂着」

上面那行 `[出口]` 之后，真机原文是：

```text
[tunnel] [出口] 内核自报出口 openvpn-exit~2（节点 kr-125.131.224.62-1771）已停止收包：10m0s 内不再选它
[tunnel] [mihomo] [OpenVPN](openvpn-exit~2) ping-restart timeout: no packet received for 1m17s
[tunnel] [mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 20s idle      ← 这条还活着
```

`openvpn-exit~2` 已经 **1 分 17 秒没收到一个包**，`openvpn-exit~1` 还活着 ——
可界面照旧显示「已连接」，流量全打在死出口上。

原因：0.2.160 的 `openvpnWatch` 只做了「记进失败记忆，下一轮排序不再选它」，
**当前连接不切**。用户得自己断开重连才行。

### 改法

`openvpnWatch` 增加一次性的切换回调：

| 机制 | 说明 |
|---|---|
| `setSwitch(apiPort, fn)` | 内核起来之后装上（那时才有 REST 端口） |
| `switched` 标志 | **只切一次** —— 反复切会把仅剩的好出口也折腾死 |
| `pickNextEgress(cands, dead, from)` | 纯函数：跳过刚死的、跳过已知死的，按候选顺序取第一个 |
| `deadSet()` | 给切换用（`deadNames()` 现在复用它的实现） |

切换动作仍是那条老规矩：`PUT /proxies/订阅出口`，**不动整份配置、不 DELETE
/connections**（0.2.152 的根因）。

日志会变成：

```text
[出口] openvpn-exit~2 已停止收包，出口组已切到 openvpn-exit~1（新连接走它）
```

三条候选全死时给的是：

```text
[出口] openvpn-exit~2 已停止收包，且没有还活着的备选出入口可切（本轮先保持）
```

—— 不会把用户搬到另一条死链上再死一次。

## 3. 新增硬门禁用例（已同步 `ci.yml`）

`engine/egress_switch_dead_test.go`

| 用例 | 守什么 |
|---|---|
| `TestPickNextEgressSkipsDeadAndSelf` | 死哪条跳哪条，按候选顺序取第一个活着的 |
| `TestPickNextEgressAvoidsAlreadyDead` | 不切到已判死的；全死时返回空 |
| `TestPickNextEgressDegenerate` | nil / 空候选 / 唯一候选就是自己 → 返回空 |
| `TestOpenVPNWatchSwitchesOnce` | 两条出口先后死，只切一次 |
| `TestOpenVPNWatchNoSwitchBeforeKernel` | `apiPort=0` 时仍记失败记忆，但不尝试切 |

CI 的 `go test -run` 是显式模式，已把
`TestPickNextEgress|TestOpenVPNWatchSwitchesOnce|TestOpenVPNWatchNoSwitchBeforeKernel`
加进 `engine` job。

## 4. 没动的东西

- 出口回退判据（0.2.164 的 `egressLeakFor`）：同 /24 / 同国家都放行。
- 预热满窗 20s / 失败短窗 8s（0.2.162）。
- 交接探测第 1 次超时早判（0.2.163）。
- `freshOpenVPNIDs` 的「垫后 + 不删候选 + 不清记忆」。
- MTU 链、三出口预渲染。

## 5. 验证方式

真机挂着跑，等某条出口 `ping-restart`，盯这一行：

```text
[出口] openvpn-exit~N 已停止收包，出口组已切到 openvpn-exit~M（新连接走它）
```

判定：

1. 出现切换行之后，新连接应该走 `~M`，不再全打在死出口上；
2. 切换**只出现一次**（同一轮里第二条出口再死，不该再切）；
3. 不应出现 `DELETE /connections` 相关日志（那会把刚切好的链路掐断）。

---

## 附：这一轮还看到的两条（下一版候选）

```text
[vpn] 测速流中断：failed to connect to speed.cloudflare.com/198.19.0.5 (port 443) from /198.18.0.1 after 5000ms
[selfcheck] egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
```

`speed.cloudflare.com` 被解析成了 **198.19.0.5** —— 那是内核 tun 自己的地址段
（198.19.0.1/30 所在的 198.18.0.0/15 fake-ip 池）。测速请求打到了内核自己身上，
所以恒报「测不出」。这是 `[selfcheck]` 假阴性的真正机制，比「测得太早」更具体，
留作下一版主攻。

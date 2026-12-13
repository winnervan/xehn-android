# 0.2.167 发布说明

> 一句话：**前置会话重握手到十几次还在用，是因为没人把它从缓存里摘掉。**
> 现在超过 6 次就摘，下一轮换一个端点。

## 1. 上一版（0.2.166）真机结果

**fake-ip 那条已经修掉了**：整份日志再没有 `speed.cloudflare.com/198.19.0.5`。

测速失败换成了另一种原因：

```text
[vpn] 测速流中断：Unable to resolve host "speed.cloudflare.com": No address associated with hostname
[selfcheck] egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
```

这是**隧道内 DNS 解析不出来**（`No address associated with hostname`），
和 fake-ip 是两件事 —— 说明 0.2.166 的拒绝表生效了（不再拿假地址去 dial），
但这一轮的 DNS 本身坏了，见 §4。

## 2. 这一版修的：坏前置端点被反复复用

真机原文（同一轮里）：

```text
[tunnel] [front] 内核自报前置重握手（第 3 次）：… Handshake did not complete after 5 seconds, retrying (try 2)
[tunnel] [front] 内核自报前置重握手（第 4 次）：… Handshake did not complete after 5 seconds, retrying (try 3)
…
[tunnel] [front] 内核自报前置重握手（第 19 次）：… Retrying handshake because we stopped hearing back after 15 seconds
[tunnel] [front] 内核自报前置重握手（第 20 次）：… Handshake did not complete after 5 seconds, retrying (try 18)
…
[tunnel] [front] 内核自报前置重握手（第 22 次）
```

**22 次**，中间连着 `try 2…19` —— wireguard 一直在握不上手。

而同一条端点 `8.6.112.117` 连续三轮都被缓存排到最前，上游实测一路掉：

| 轮次 | 上游实测 | 结果 |
|---|---|---|
| 第 1 轮 | 2081 KB/s | 3 中继全灭 |
| 第 2 轮 | 1511 KB/s | 3 中继全灭（8s 短窗） |
| 第 3 轮 | 571 KB/s | **交接后不转发**，才被摘掉 |

之所以前两轮没被摘：`fw` 心跳那几次偏偏是通的（170ms / 181ms），
于是这条端点**既不算死、也没被遗忘**。心跳能过说明会话还能过零星包，
但它已经撑不起实际流量了 —— 快 53 秒才连上就是这么来的。

### 改法

`frontWatch` 增加一个「重握手超标」判定与一次性回调：

| 机制 | 说明 |
|---|---|
| `frontFlapFlood = 6` | 阈值。健康轮次 flaps 是 **0–1** 次（§6 第 1 条：空闲重握手是正常行为），6 次意味着至少三个完整周期都没握上 |
| `frontFlapVerdict(flaps)` | 纯函数，便于用例钉住（`>= 6`） |
| `setFloodHook(fn)` + `floodFired` | 越过阈值时**只回调一次** —— 摘除没有累积效果 |
| engine 侧 | `forgetVerifiedEndpoint` + `forgetEndpointIf` 把这条端点从「已验证」池摘掉，下一轮换一个 |

**刻意没做的事**：不在超标时断开重连。用户可能正靠那点残余流量在用，
而「摘掉端点」只影响下一轮排序，不动当前会话。

日志会多出这一行：

```text
[front] 前置重握手 6 次（阈值 6）：这条会话已失效，摘掉端点 8.6.112.117，下次不再优先选它
```

## 3. 新增硬门禁用例（已同步 `ci.yml`）

`engine/egress_front_verdict_test.go`

| 用例 | 守什么 |
|---|---|
| `TestFrontFlapFloodThreshold` | 0~2 次不许判坏（正常抖动）；阈值和真机 22 次必须判坏；阈值不得 < 3 |
| `TestFrontWatchFloodFiresOnce` | 数到 22 次只回调一次，且回调发生在第 6 次；计数照常到 22 |
| `TestFrontWatchNoFloodHookIsSafe` | 没装回调时不许 panic，计数照常 |

## 4. 这一轮还看到两件事（下一版候选）

### ① 隧道内 DNS 解析不出域名

```text
[vpn] 测速流中断：Unable to resolve host "speed.cloudflare.com": No address associated with hostname
```

出现 **7 次**，且此时 `[dns] 防泄漏：下发 1.1.1.1,8.8.8.8` 已经下发。
而 `[mihomo] [TCP] … --> cp.cloudflare.com:80` 一直在通 —— 内核自己那条路好的，
坏的是**宿主栈的 DNS**。这与「前置会话半死」同时发生，很可能是同一根因的下游。

### ② App 被系统杀掉

```text
[app] 上次退出原因：其它（reason=13）desc=[FORCE STOP] stop com.xiaohe.vpn due to killVpnConnection
[app] 上次退出原因：其它（reason=13）desc=[UNKNOWN] stop com.xiaohe.vpn due to o-stop(40)
```

连着两条 `UI 启动 0.2.166(169)` + `连接前预注册账号` —— 用户在杀进程，
不是崩溃（没有 `[app] 崩溃` 标记）。这条先记录，不作为本版目标。

## 5. 没动的东西

- fake-ip 拒绝表（0.2.166）。
- 出口回退判据（0.2.164）、出口判死当场切（0.2.165）。
- 预热满窗 20s / 失败短窗 8s、交接探测第 1 次超时早判。

## 6. 验证方式

真机连一次，盯这两行：

```text
[front] 前置重握手 6 次（阈值 6）：这条会话已失效，摘掉端点 X，下次不再优先选它
[tunnel] [warp] 端点复用缓存：N 个历史可用端点排到最前     ← 下次应该换了一批
```

判定：

1. 出现「摘掉端点」之后，下一次连接的首选端点应该**不再是**它；
2. 连续几轮的上游实测不应该再一路下滑（2081 → 1511 → 571 那种）；
3. 若某轮 flaps 只到 1~2 次，说明这条端点健康，不该被摘（日志里不该有那行）。

# 0.2.201 — tun 黑洞的根因：dup 撞上旧内核的 fd 号

## 结论

**「tun 在重连轮次完全不转发」的根因是 dup 给新内核的 fd 号，正好是上一轮内核
正在收尾时用的那个号。** 旧内核的收尾把它 close 掉，sing-tun 拿不到有效 fd，
TUN 适配器根本没建起来 —— 系统 tun 就此变成黑洞。

两份真机日志、7 个样本，相关性 **100%**：

| 日志 | 轮次 | dup→fd | 上一轮内核的 tun fd | 撞号 | `[TUN]` 行 | tun |
|---|---|---|---|---|---|---|
| 0.2.199 | 1 | 5 | — | 否 | 有 | 通 |
| 0.2.199 | 2 | 5 | **5** | **是** | **无** | 死 |
| 0.2.199 | 3a | 168 | 5 | 否 | 有 | 通 |
| 0.2.199 | 3b | 168 | **168** | **是** | **无** | 死 |
| 0.2.200 | 1 | 5 | — | 否 | 有 | 通 |
| 0.2.200 | 2 | 147 | 5 | 否 | 有 | 通（慢） |
| 0.2.200 | 3 | 147 | **147** | **是** | **无** | 死 |

「无」不是限流吃掉的：0.2.200 第 3 轮第 450–466 行里，紧挨 `Mixed(http+socks)
proxy listening` 的位置是空的，前后都没有「上一秒省略」标记；而第 2 轮同一位置
（217–232 行）明明白白有这两行：

```
[TUN] use tun name tun0 for fd 147
[TUN] Tun adapter listening at: tun0(fd=147)([198.19.0.1/30],[]), mtu: 1192, … auto route: false
```

## 机制

`subout.Stop()` 只调 `executor.Shutdown()`，它返回之后旧内核的 goroutine 还在跑。
0.2.200 第 3 轮日志里能直接看到：第 368 行已经打了 `Mihomo shutting down`，
可 400–443 行仍持续输出该实例的

```
[mihomo] [OpenVPN](openvpn-exit~1) error reading packet from OpenVPN link: EOF
[mihomo] [WG](warp-base) peer(bmXO…fgyo) - Sending keepalive packet
```

一直到第 451 行新内核启动。也就是说**旧内核在和新内核抢同一个 tun**：它收尾时
close 自己那个 fd 号（147），而这个号已经被我们的 `dup` 分配给了新内核。

`dup(2)` 挑的是**当前最小空闲号**，旧内核一旦放号，下一个 dup 必然挑到它 —— 这不是
运气问题，是必然。所以只有「上一轮正好没有 mihomo tun」的首连才稳定可用。

## 修法

`dupTunFDAvoiding(fd, avoid)`：用 `F_DUPFD` 让内核从 `>= avoid+1` 里挑号，
新 fd 严格大于上一轮内核那个号，整段低号区都不碰。`warpBackend` 用
`lastKernelTunFD` 记住上一次的号，原生出口和订阅模式两条路都换过去。

日志也跟着把三个号都打出来，下一份日志可以直接看有没有避开：

```
内核用 tun fd 148（dup 自 150，避开上一轮 147，避免 fdsan 双主导致闪退）
```

用例 `TestDupTunFDAvoidingSkipsBusyNumber` 先证明「普通 dup 关掉再 dup 会拿到同一个号」
（bug 是真的），再断言避号模式下新号 ≠ 且 > 要避开的号，且两个 fd 都还能 `fstat`。

## 顺带保留的 0.2.200 诊断

`selfcheckVerdict` 在 `tunnel<=0` 且 `egress>0` 时不再说「测速端点被墙」，改成
「出口本身是通的，但系统 tun 没把包交给内核」。

## 下一轮验证点

重连轮次的日志里，`内核用 tun fd N（… 避开上一轮 M …）` 应当满足 `N > M`，
且 `[TUN] Tun adapter listening at:` 必须出现在每次 `Start initial configuration` 之后。
两条都满足而 tun 仍然不通，才说明还有第二个原因。

## 计数

自检 123 → **125**。

# 0.2.116 · [selfcheck] 一行定位「慢在哪一层」

本版只加诊断，不改数据面行为：引擎的转发路径、选举逻辑、参数都没动。

## 为什么

0.2.104 → 0.2.115 的每一次「慢」，流程都是一样的：

1. 用户说「只有几十兆」；
2. 我请他点「分享日志」，等他把 400 行贴回来；
3. 我在里面找 `[diag] 系统隧道 1 流/4 流` 与 `上游实测 ≈N KB/s` 两行；
4. 才能判断是端点抽奖还是本机转发慢。

一轮一天。而 `docs/kb-index.md` 里那张判据表已经固定了 —— 既然判据是确定的，
就不该每次都靠人读日志。

## 做法

连上 8 秒后（避开慢启动），引擎量一次**用户真实在走的那条路**（系统 tun，见
`warp/diag_system.go` 的 `ProbeSystemTunnelBps`），再从端点池取出该端点的上游实测
（`warpBackend.verifiedBpsFor`），打一行：

```
[selfcheck] ep=8.6.112.80:2408 proto=awg upstream=610KB/s tunnel=568KB/s verdict=upstream_low hint=上游本身慢：端点抽奖或运营商限速，换节点 / 等下一轮择优
```

| verdict | 条件 | 含义 |
|---|---|---|
| `ok` | tunnel ≥ 1 MB/s | 这条链够快，慢在服务端/单线程应用 |
| `forward_slow` | upstream ≥ 1 MB/s 且 tunnel < 1 MB/s | 瓶颈在本机转发段，**换节点永远白试** |
| `upstream_low` | upstream 有值但 < 1 MB/s，tunnel 也慢 | 端点抽奖/运营商，换节点或等下一轮 |
| `tunnel_slow_no_baseline` | tunnel 慢且 upstream 没数据 | 订阅/直连节点，缺上游基线，先补测 |
| `tunnel_unreachable` | tunnel 测不出 | 不是速度问题，先查连通性 |

三条工程约束（都写进了代码注释）：

- **不能用 Connect 的 ctx**：那个 goroutine 返回就 `cancel()`，自检还没睡醒就被取消，
  所以用 `context.Background()` + 状态复核；
- **结论必须挂在当前会话上**：探测要十几秒，期间可能已断开或换了节点，所以前后各查
  一次 `state == connected && endpoint` 没变；
- **`0` 不等于 `0KB/s`**：没测出来写 `n/a`，否则会被读成「测了，是 0」。

## 顺带

- 有单测了：`engine/selfcheck_test.go` 钉住五条 verdict 与 `n/a` 规则；
  CI 里 `go test -run TestSelfcheck` 是**硬门禁**（第一个真正会拦的红线）；
- 删掉了原来「每进程一次」的 `DiagSystemTunnelSpeed` 调用 —— 它只报数字不做判断，
  信息量已被 `[selfcheck]` 覆盖，留着等于一条会话里跑两次探针。

## 下一步

1. 真机跑一轮，看 `verdict` 与用户体感是否一致；不一致的那一格就是判据错了，改测试；
2. `go vet` 提为硬门禁；
3. 上游基线补：订阅/直连节点目前落在 `tunnel_slow_no_baseline`，需要给订阅节点也算一次上游。

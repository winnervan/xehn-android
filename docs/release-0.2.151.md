# 0.2.151 · 看门狗把本轮刚建好的 tun 当残留关掉

## 症状

真机（2026-12-11，0.2.149/0.2.150）：每次点连接都在 ~3 秒后失败，一轮里重复三次，
日志里紧跟着的是：

```
[tunnel] 系统 tun 已失效（bad file descriptor）：连接多半已被取消，请重新连接
```

用户视角就是「点了没反应 / 一直连不上 / 刷不出节点」。

## 根因：状态机的一个窗口

订阅模式（含 OpenVPN 出口）的连接顺序是：

```
① establish 系统 tun            ← tunPfd 已挂上，引擎状态还是 idle
② 拉订阅 / 读缓存（prepareSubNodes，真机上可能几十秒）
③ e.startSubMode(fd)            ← 引擎这才开始 dup(fd) 建 tun 入站
```

而看门狗的兜底判据是「**有 tun 且状态是 idle/error** → 当成失败残留关掉」，
注释里给的理由是「连接建立中的 tun 不会命中（同在主线程，状态会先变 connecting）」。

这句话对订阅模式不成立：②那段是个 `withContext(Dispatchers.IO)` 长任务，
引擎状态**仍然是 idle**。于是：

```
① watchdog（5s 一跳）：hasTun=true, state=idle → closeTun() + stopSelf()
② 连接协程继续：e.startSubMode(已关闭的 fd) → dup 失败 → EBADF
```

tun 是我们自己关的，不是节点的问题，也不是用户的 fd 被系统回收。
每次连接都会命中一次（5 秒内必然跳到），所以「每次都死、每次约 3 秒」。

## 改法

`startWatchdog` 的残留判据加一条：**没有任何正在进行的连接协程**才算残留。

```kotlin
val busy = connectJob?.isActive == true || subExitJob?.isActive == true
if (hasTun && !busy && (snapshot.state == "idle" || snapshot.state == "error")) { … }
```

- `connectJob` 是连接流水线（含订阅模式的 `withContext`），`subExitJob` 是订阅出口
  那一轮；订阅模式下两者指向同一个 Job。
- 反过来，`busy && hasTun` 时记一笔日志解释「这是本轮刚建的 tun，不清理」，
  限流 30 秒一次，免得下次看日志又把「tun 挂着 + idle」误判成残留。
- 真正的残留仍然会被收掉：连接协程有 200 秒上限（`CONNECT_OUTCOME_TIMEOUT_MS`），
  协程一结束 `busy` 就是 false，下一跳看门狗照旧清理。

## 顺带：把 0.2.150 的用例真正跑起来

0.2.150 新增的 `TestEgressProbeURLsAreLiteralAndNoRedirect` /
`TestEgressProbeURLRotates`（根包）、`TestTraceURLByIPIsLiteralIPAndHTTPS` /
`TestParseTrace*`（subout）之前只被 `go vet` 类型检查过 —— CI 的硬门禁是
`go test -run '<固定 pattern>'`，不匹配就等于没跑。这一版把它们加进 `-run`。

## 这一版**没有**动的

- 订阅模式启动失败仍然「一次就收摊」，没有自动重建 tun 重试一次。
  fd 被别处关掉（用户断开又立刻重连）时，理论上还会看到一次 EBADF ——
  但那条路现在不会再被看门狗主动制造出来。
- `warp-base` 反复 `Retrying handshake` 时的主动换端点。

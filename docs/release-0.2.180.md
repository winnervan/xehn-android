# 0.2.180 发布说明

> 一句话：**0.2.179 的判据 1 生效了（空闲重握手不再计数），但判据 2 露了底 ——
> 「重握手」这句话在数据面已经通了的时候照样出现，而且计数会从上一条端点继承。**
> 这一版让重握手**等应答来销账**，并让计数跟着端点走。

---

## 1. 0.2.179 真机判读（整份 vpn.log）

### ① 判据 1：成立

同一份日志里两段对照：

```text
[tunnel] [front] 内核在重试握手（空闲超时触发，属正常维护；不计入「会话断了」）
[tunnel] [mihomo] [WG](warp-base) peer(…) - Retrying handshake because we stopped hearing back after 15 seconds
…（同段之后的 try 2）
[tunnel] [front] 前置小结：心跳 0/0 通（最长连续失败 0 次），内核自报重握手 1 次
```

空闲那句出现了、**没有**进计数（小结里只有同段 `try 2` 那一次）。0.2.178 之前的
「一句空闲 = 一次断线」已经不成立。

### ② 判据 2：更糟的一层被拍出来了

```text
[tunnel] 前置就绪（warp-base 可过数据，1s）
[tunnel] 前置交接后数据面已通：167 ms（第 1/3 次）          ← 这条链路是好的
[tunnel] [front] 内核自报前置重握手（第 4 次）：… Handshake did not complete after 5 seconds, retrying (try 3)
[tunnel] [mihomo] [WG](warp-base) peer(…) - Received handshake response   ← 同一秒就握上了
[tunnel] [front] 内核自报前置重握手（第 5 次）：… retrying (try 4)
[tunnel] [front] 前置小结：心跳 0/0 通（最长连续失败 0 次），内核自报重握手 5 次
```

而那一轮 `[selfcheck] … egress=775KB/s tunnel=802KB/s verdict=egress_limited`。

也就是说：**`Handshake did not complete after 5 seconds` 不是「会话断了」，是「这一次
initiation 没在 5 秒内被应答」** —— awg 的 `jc/jmin/jmax` 垃圾包与 `i1` 会把应答推后，
wireguard 那个定时器先到期、重发一次 initiation、打这一句；应答随后就到。
0.2.179 只是把「空闲那句」摘出去了，这一句仍然在数。

### ③ 第二笔错账：计数跨端点继承

```text
[vpn] 上一次收尾未完成，已复位（本次重新连接）
[tunnel] [warp] 8.6.112.106:2408 上游实测 ≈577 KB/s，达标          ← 新端点，自己还没失败过
[tunnel] [front] 内核自报前置重握手（第 6 次）：… retrying (try 2)
[tunnel] [front] 前置重握手 6 次（阈值 6）：这条会话已失效，摘掉端点 8.6.112.106:2408
```

那 6 次里有 5 次属于上一个端点（8.6.112.7）。`fw` 在一次连接内跨端点复用，
于是**新端点替旧端点背锅**，上来就被摘掉。

### ④ 顺带确认正常的三条

| 观测 | 结论 |
|---|---|
| `[出口] openvpn-exit~1 … 已停止收包` + `出口组已切到 openvpn-exit` | 0.2.165「出口死了当场切」在工作 |
| `出口数据面连续 3 次探测失败 → 自动重连（第 1 次）` | 出口判死路径在工作（这次是真死：`ping-restart timeout: no packet received for 1m45s`） |
| `[selfcheck] DNS 自诊判读：DNS 这条链正常…不要把 tunnel=n/a 记在 DNS 账上` | 0.2.175/176 的 DNS 结论稳定复现（三条 2–5ms 全回 fake-ip `198.19.0.7`） |

---

## 2. 这一版改什么

### ① 重握手要「有应答来销账」（`front_watch.go`）

新增 `frontHealMarkers`：

```go
var frontHealMarkers = []string{
	"Received handshake response",
	"transport packet lined up with another msg type",
}
```

`observe` 的口径变成「记账 → 等销账」：

- 命中 `Handshake did not complete after` → `flaps++`，并置 `unresolved`；
- 命中上面任一句 → 若 `unresolved` 则 `flaps--`、`healedFlaps++`，打一行
  `[front] 重握手之后又收到握手应答（自愈）：重握手计数退回 N 次（累计已自愈 M 次…）`；
- 一句应答只销一次账（`Received handshake response` 在健康会话里每次 rekey 都有，
  不能拿它把整轮清零）。

结果是两种形状自动分开：

```text
真断（0.2.166）：try 2…19 中间没有任何应答 → 计数一路涨 → 阈值 6 照旧摘端点
健康（0.2.179）：每次超时之后紧跟一句应答 → 计数退回 0 → 不摘端点
```

小结多一段：`；另有 N 次重握手后自愈（已销账，不计）`。**必须写出来**，
否则「重握手 0 次」会被读成「内核一次没重握手」。

### ② 计数跟着端点走（`noteEndpoint`）

`connectNativeWARPOpenVPN` 每换一个前置端点就调 `fw.noteEndpoint(baseEndpoint)`：
端点变了 → `flaps`、`unresolved`、`floodFired` 全部清零，并落一行
`[front] 换了前置端点（A → B）：重握手计数清零，新会话自己重新记账`。
同一个端点重复上报不清零（否则计数永远涨不上去，摘端点失效）。

### ③ `[front]` 进免限流白名单（`VpnLog.kt`）

这一版的判据全在 `[front]` 行上，而坏会话一轮能刷二十来行 `[front]`，
正好撞进「同类 3 行/秒」——等于把判据本身喂给限流。和 0.2.161 给 `[出口]`
加白名单是同一个教训。

---

## 3. 硬门禁（CI 里显式 `-run`，新增四个）

| 用例 | 守什么 |
|---|---|
| `TestFrontHealLineDetector` | 哪两句算「又握上了」，且不许同时落进断线/空闲判据 |
| `TestFrontFlapSelfHeals` | 十轮「超时 + 应答」之后 `flaps=0`，小结写出自愈次数 |
| `TestFrontFlapStillFloodsWithoutHeal` | 一次应答都没有时照旧数到阈值并摘端点 |
| `TestFrontFlapNeedsOwnHeal` | 一条应答只销一次账 |
| `TestFrontWatchResetsPerEndpoint` | 换端点清零；端点没变不清零；新端点自己数到阈值仍要摘 |

## 4. 下一份真机日志要看的四行

1. `[front] 重握手之后又收到握手应答（自愈）：重握手计数退回 0 次` —— 0.2.179 那种形状应变成这样；
2. `[front] 前置小结：… 内核自报重握手 0 次；另有 N 次重握手后自愈（已销账，不计）`；
3. 健康轮**不该**再出现 `前置重握手 6 次（阈值 6）… 摘掉端点`；
4. `[front] 换了前置端点（…→…）：重握手计数清零` 之后，新端点的计数从 1 开始。

真断（`try 2…19` 中间无应答）仍要照常摘端点 —— 这条不许被这一版弄丢。

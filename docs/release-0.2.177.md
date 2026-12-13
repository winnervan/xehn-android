# 0.2.177 发布说明

> 一句话：**0.2.176 的 DNS 自诊把「DNS 到底好不好」判出来了 —— 好。**
> 但同一份日志里它也判错过一次，而且判错的理由跟另一处 59.7 秒假失败是同一条：
> **敲错了门，却当成「链路坏」。**

---

## 1. 0.2.176 真机结果

### ① 好消息：DNS 有一条完整的好证据

```text
[selfcheck] DNS 自诊 查询 speed.cloudflare.com：198.18.0.2:53→fake-ip 198.19.0.6/3ms · 1.1.1.1:53→fake-ip 198.19.0.6/4ms · 8.8.8.8:53→fake-ip 198.19.0.6/7ms · 宿主栈→198.19.0.6
[selfcheck] DNS 自诊判读：DNS 这条链正常（tun 网内那台已答 fake-ip，宿主栈也能解析）：不要把 tunnel=n/a 记在 DNS 账上
```

三台 DNS 都是 **3–7 ms** 回 **fake-ip**，宿主栈拿到的也是同一个 fake-ip。
也就是说 **0.2.175 的 `dns-hijack` 是生效的**，「DNS 悬案」到此关上：
那几轮 `tunnel=n/a` 不是 DNS 的账。

同一段的旁证：`[tunnel] [TCP] 198.18.0.1:48350 --> speed.cloudflare.com:443 match Match using 订阅出口`，
名字被内核还原成域名、交给出口 —— fake-ip 的完整回路在跑。

### ② 但它也判错过一次，而且错得很危险

```text
[tunnel] [mihomo] Closing outdated proxy [openvpn-exit] … Device closed
[selfcheck] DNS 自诊 查询 speed.cloudflare.com：198.18.0.2:53→无应答（超时） · 1.1.1.1:53→无应答（超时） · 8.8.8.8:53→无应答（超时） · 宿主栈→超时
[selfcheck] DNS 自诊判读：hijack 没接住 tun 网内 DNS（198.18.0.2:53 无应答）：0.2.175 的 hijack 表项没生效…
```

那一刻用户刚点断开、mihomo 已经关了 —— 四条查询当然全超时。
**我们把一个已经不存在的前提写成了结论。** 若下一版照这句去改 `dns-hijack`，
就是把一个已经修好的东西改坏。

### ③ 真正的坑：59.7 秒假失败，原因是心跳敲了旧端口

```text
[tunnel] [mihomo] RESTful API listening at: 127.0.0.1:42059          ← 换端点后新内核
[tunnel] [front] 前置心跳 5 失败：控制器请求失败: Get "http://127.0.0.1:41667/proxies/warp-base/delay…
                 dial tcp 127.0.0.1:41667: connect: connection refused（连续 1 次）
[tunnel] 前置交接后数据面未通（第 1/3 次）：Timeout
[tunnel] [front] 前置心跳 6 失败：Timeout（连续 2 次）
[tunnel] [front] 前置小结：心跳 4/6 通（最长连续失败 2 次），内核自报重握手 0 次
[engine] 连接失败: 前置交接后数据面不通：第 1 次探测超时且前置心跳也不通
[diag] 连接结束（成功=false） fd=210 goroutines=108 耗时=59.7s
```

`41667` 是**上一个**内核实例的端口。换端点重来会重建 mihomo，端口每次都不一样，
而心跳 goroutine 是带端口起来的，没人更新它 —— 它一直敲一扇已经关掉的门。
于是 0.2.163 的早判拿到一条 `connection refused`，读成「整条链路在抖」，
第 1 次探测就放弃，白烧 59.7 秒；**下一轮同一个中继 16.2 秒就连上了**。

### ④ 顺带看到的两件事（这一版不动）

- 217 个节点的握手测速：**153 能握手、112 测到速度**，另有 40 多个是
  `速度未测（没有收到数据（状态: HTTP 429））` —— 测速目标被限流，排序会漏节点。
- `forward_slow` 还在：`egress=516KB/s tunnel=329KB/s`、`egress=618KB/s tunnel=144KB/s`。
- `[mihomo] [UDP] 198.18.0.1:38581 --> 114.114.114.114:53` 这类 UDP:53 仍被当普通
  UDP 转进出口（不是我们下发的 DNS，来自别的应用），记一笔。

---

## 2. 这一版改什么：结论只能来自「问到了」的证据

三处，同一个原则 —— **端口/会话失效时我们什么都没测到，不许写成链路结论**。

### ① frontWatch 记住「当前是哪颗内核的端口」

`frontWatch.setAPIPort(apiPort)` 在每建一颗内核时更新；心跳每拍重新读一次端口，
发现端口变了（内核换了一颗）就退场，把位置让给新实例起来的那个心跳。

### ② 心跳从 bool 变三态，控制器不可达单独计数

```go
type frontProbeState int
const (frontProbeUnknown; frontProbeOK; frontProbeDead)
```

- `frontControllerDown()` 认 `控制器请求失败` / `connection refused` / `Server closed`
- 命中 → `notePortDown()`：单独一行 `前置心跳未取到（第 N 次）…控制器不可达，不计入心跳成败`
- **不计入 ok/fail/streak**，所以「最长连续失败」和 `frontLaggyVerdict` 不会再被污染
- 小结写明：`…；另有 N 次没问到（控制器不可达，不计）`

### ③ 早判只在「问到了、前置没让字节过去」时成立

`frontProbeVerdictOf(flaps, state)`：

| flaps | 心跳 | 结论 |
|---|---|---|
| >0 | 任意 | 判死（会话已断，等下去只是把 5 秒白送） |
| 0 | dead | 判死（问到了，前置确实不过字节） |
| 0 | ok / **unknown** | 继续等剩余 2 次探测 |

### ④ DNS 自诊先问一句「隧道还在不在」

用**字面 IP** `1.1.1.1:443`（不吃 DNS）拨一次 TCP，不通就整段跳过：

```text
[selfcheck] DNS 自诊跳过：1.1.1.1:443（字面 IP，不吃 DNS）此刻都不通，链路已停或没在转发 —— 这时任何 DNS 查询都会超时，不能当 hijack 的结论
```

---

## 3. 新增硬门禁用例（已同步 `ci.yml`）

| 用例 | 守什么 |
|---|---|
| `TestFrontProbeEarlyVerdict`（补一档） | 心跳 `unknown` 必须继续等（0.2.176 的 59.7s 就死在这一档） |
| `TestFrontControllerDownDetectsRefused` | 按真机原句逐字识别「端口失效」，认不出来又会读成「前置不通」 |
| `TestFrontWatchPortFollowsKernel` | 换内核后端口必须更新；nil 安全 |
| `TestFrontWatchPortDownNotCounted` | 端口失效不许算进 `心跳 x/y 通`，小结要写「另有 N 次没问到」 |
| `TestFrontWatchPortFailLeavesStreakAlone` | 端口失效不许把「最长连续失败」刷上去（laggy 判据吃这个数） |
| `TestSelfcheckLiveness` | 通/不通两档都判得准（判错任何一档都有代价） |
| `TestSelfcheckLivenessAddrIsLiteralIP` | 前置问句必须是字面 IP，否则 DNS 一坏连自诊都问不出去 |

---

## 4. 没动的东西

- `dns-hijack`（0.2.176 已证生效，这一版不动它）
- 0.2.169 的 laggy 判据本身、0.2.174 的 mixed-port 复核、0.2.165 出口切换
- 测速目标 / 217 节点握手测速器 / `forward_slow`（单独排队）
- MTU 链（1280 / 1192 / 1160）、`minSdk = 23`

---

## 5. 验证方式

下一份日志看三处：

1. `[front] 前置小结` 若出现「另有 N 次没问到」→ 端口失效已不再冒充心跳失败；
2. 出现 `前置心跳未取到（第 N 次）…控制器不可达` 之后**不再**紧跟
   `第 1 次探测超时且前置心跳也不通` 这条失败 → 59.7s 假失败关上了；
3. `[selfcheck] DNS 自诊` 只在链路活着时出现；断线那一轮应变成
   `DNS 自诊跳过：1.1.1.1:443 …`。

排队下一版（按优先级）：`HTTP 429` 测速限流 → `forward_slow`（本机转发段）。

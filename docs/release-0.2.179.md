# 0.2.179 发布说明

> 一句话：**0.2.178 的就绪等待生效了 —— 四次尝试全部走到「前置交接后数据面已通」，
> 连接 22.9s / 23.1s / 29.1s。**
> 但日志里露出一个更早就该修的东西：**一边说链路通，一边把这条链路扔进垃圾桶。**

---

## 1. 0.2.178 真机结果

### ① 就绪等待确认生效

```text
[tunnel] [mihomo] [WG](warp-base) Interface state was Down, requested Up, now Up
[tunnel] 前置就绪（warp-base 可过数据，2s）
[tunnel] 前置交接后数据面已通：173 ms（第 2/3 次）
```

0.2.177 那套「起内核几十毫秒后立刻探测 → Timeout → 心跳 1 失败 → 换端点」的连招
**没有再出现**。成功轮：`22.9s` / `23.1s` / `29.1s`，`egress=289～377 KB/s`。

### ② 但抓到一处自相矛盾的判据

同一轮日志里：

```text
[tunnel] [front] 前置心跳 1：239 ms（内核自报重握手 0 次）
[tunnel] [front] 前置心跳 2：173 ms（内核自报重握手 2 次）
[tunnel] [mihomo] [WG](warp-base) peer(…) - Retrying handshake because we stopped hearing back after 15 seconds
[selfcheck] ep=8.6.112.219:2408 … tunnel=336KB/s
```

**心跳一直通、隧道一直在 300KB/s 传字节，而 `flaps` 在往上爬。**
`frontFlapFlood = 6` 一到就会打「这条会话已失效，摘掉端点」。

0.2.177 的日志里已经是明摆着的：

```text
[tunnel] [front] 前置小结：心跳 5/6 通（最长连续失败 1 次），内核自报重握手 6 次
[tunnel] [front] 前置重握手 6 次（阈值 6）：这条会话已失效，摘掉端点 8.6.112.231:2408
```

### ③ 根因：§6 第 1 条早就证伪过，判据没跟上

`README`/必读 §6 第 1 条写得很清楚：

> `Retrying handshake because we stopped hearing back after 15 seconds` 是正常空闲行为，
> 不是故障。45 秒窗口里探针 10/10 全绿时它照样出现。keepalive 压不住它的原因：
> 那个 15s 计时器看的是「有没有收到任何入站包」，而 keepalive 不会引发回包。

而 `frontFlapMarkers` 里**一直**有这一句 —— 文档把它判成正常，代码把它数成故障。
于是 `frontFlapFlood` 摘的是健康端点，0.2.163 的早判也会拿它当「会话已断」的证据。

---

## 2. 这一版改什么：只给「真断」计数

```go
// 0.2.179：只留一句（握手没完成 = 会话确实不成立）
var frontFlapMarkers = []string{"Handshake did not complete after"}

// 已知的正常空闲维护：只打一行说明，不计数、不触发摘端点
var frontIdleMarkers = []string{"Retrying handshake because we stopped hearing back"}
```

`observe()` 先看一眼是不是空闲重握手：是就**只报第一次**并注明
`（空闲超时触发，属正常维护；不计入「会话断了」）`，然后返回。

于是：

| 内核原话 | 含义 | 计入 flaps | 摘端点 |
|---|---|---|---|
| `Handshake did not complete after 5 seconds` | 握手没完成，会话不成立 | ✅ | 6 次后 |
| `Retrying handshake because we stopped hearing back after 15 seconds` | 空闲维护（§6 第 1 条） | ❌ | ❌ |

`frontFlapFlood`、0.2.163 的早判、0.2.177 的三态**一个字没改** —— 改的是喂给它们的计数。

---

## 3. 新增硬门禁用例（已同步 `ci.yml`）

| 用例 | 守什么 |
|---|---|
| `TestFrontIdleRetryNotCounted` | 空闲重握手刷 10 次，`flaps` 必须还是 0，且只报一行 |
| `TestFrontRealHandshakeFailureStillCounts` | 真失败照数，仍能触发摘端点（删的是判据不是能力） |
| `TestFrontIdleAndRealTogether` | 两句交替出现时只数真失败 |
| `TestFrontFlapDetector`（改） | 把空闲那句从「必须认出」挪到「不能算断」 |

---

## 4. 没动的东西

- 0.2.178 的就绪等待、0.2.177 的三态与端口跟随、0.2.176 的 DNS 自诊
- `dns-hijack` / fake-ip、MTU 链、`minSdk = 23`
- 出口预热窗口（20s / 8s）与 mixed-port 串行复核

---

## 5. 验证方式

下一份日志里：

- 出现 `[front] 内核在重试握手（空闲超时触发，属正常维护；不计入「会话断了」）`
  之后，`前置小结` 里的「内核自报重握手 N 次」**不应再跟着一起涨**；
- 链路正常的一轮不该再出现 `前置重握手 6 次（阈值 6）… 摘掉端点`；
- 真断（`Handshake did not complete`）仍会照常计数并摘端点。

排队下一版：`HTTP 429` 测速限流 → `forward_slow`（本机转发段，本轮 197～336KB/s）
→ 出口 AUTH_FAILED 的重复登录（本轮出现 3 次 `make OpenVPN handshake: AUTH_FAILED`）。

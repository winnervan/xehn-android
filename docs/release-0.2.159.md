# 0.2.159 · 前置抖动还没解决，所以改成「能自己验」的一条刀

## 0.2.158 没修好（实话）

用户 2026-12-12 07:3x 的日志（0.2.157 → 0.2.158 覆盖装）：

```
[acct] 已注册前置专用账号（内核前端的 wireguard 用它，避免同一把私钥两条会话互踢）
[tunnel] 前置交接后数据面已通：162 ms（第 1/3 次）
[WG](warp-base) - Sending keepalive packet
[WG](warp-base) - Retrying handshake because we stopped hearing back after 15 seconds
[WG](warp-base) - Received handshake response
… 每 15 秒一遍 …
OpenVPN 出口：中继 xx 未能起来（出口在 32s 内没能开始转发: Timeout）× 3
```

也就是说「同一把私钥两条会话互踢」最多是个**部分**成因：换成独立设备（独立私钥、
独立地址）之后，15 秒重握手照旧。0.2.158 的账要记清 —— 它不是白做的（互踢确实是
真问题，专用账号是必需项），但它不是这条故障的全部。

同一份日志里还有一个容易被忽略的正面对照：

```
[WG](warp-base) | 10.5 秒连上，KR 家宽 28，实测 2.6 MB/s，[selfcheck] verdict=ok
```

**冷到不能再冷的那一轮是好的**。所以坏的不是「这条参数组合」，而是「同一个进程里，
交接之后那条约 15 秒就哑掉的会话」—— 这条链路的健康度必须能被观测，否则每一轮都只能
靠用户装包复现，代价是 40 分钟 × 一轮。

## 这一刀做三件事：能验、能看、能排除

### ① CI 里的「前置复现台」（新增 `frontlive` job）

坏掉的那一段恰好**不需要手机、不需要系统 tun**：它就是 mihomo 里 `warp-base` 那条
原生 wireguard 出站。于是把它单独拎出来跑：

`engine/subout/front_flap_live_test.go`（默认跳过，`XEHN_LIVE_FRONT=1` 才跑）：

1. 现注册主账号 + 前置专用账号（写进临时目录）；
2. 渲染**只含 warp-base 一条出站**的最小配置（无 tun、无 mixed-port）；
3. 按变体各观察 45 秒，每 5 秒用内核自己的 REST 接口敲一次
   `https://1.1.1.1/cdn-cgi/trace`（`/proxies/warp-base/delay`），同时数内核自报的
   `stopped hearing back` / `Handshake did not complete`；
4. 变体顺序有意安排：**前两个用同一把钥匙连两次**（专门检验「服务端旧会话残留会不会
   踢掉新会话」），后面才是参数 A/B：`awg 1280` → `awg 1240` → `awg 无 i1` → 纯 `wg`。

结果落在 ci-status 的 `runs/<run>-frontlive.log`（手机侧 `git fetch ci-status` 就能看），
不写 `<run>.json`（`record.sh` 新增 `RECORD_NO_STATE=1`，否则会把 engine/apk 写好的
最终状态覆盖成中间态），`continue-on-error`，**不阻塞 APK**。

判读：

| 现象 | 结论 | 下一刀 |
| --- | --- | --- |
| 全部变体 10/10 通 | 干净网络下前置稳定 | 抖动来自路径/DPI → 混淆与 MTU |
| 某变体开始失败 + 日志出现 `stopped hearing back` | 复现成功 | 直接在 CI 里 A/B，不再麻烦用户 |
| 只有「复跑」变体失败 | 互踢确认 | 专用账号是必需项，不是锦上添花 |

### ② 真机上的前置心跳（`engine/front_watch.go`）

`[front]` 前缀，只读旁证，不参与决策：

- 内核日志里出现那两句原话 → `[front] 内核自报前置重握手（第 N 次）：<原文>`；
- 交接验过之后每 10 秒敲一次 warp-base（最多 120 秒、连接 ctx 取消即停）：
  通 → `[front] 前置心跳 N：180 ms（内核自报重握手 1 次）`；
  不通 → `[front] 前置心跳 N 失败：Timeout（连续 2 次，内核自报重握手 4 次）`；
- 这一轮连接结束（无论成败）→ `[front] 前置小结：心跳 6/12 通（最长连续失败 3 次），内核自报重握手 4 次`。

有了它，下一份日志就能一句话分开两种完全不同的故障：

- 三个中继 Timeout 时**心跳也失败** → 前置已死（问题在 wireguard 会话）；
- 三个中继 Timeout 时**心跳全通** → 前置活着，坏的是出口/中继（别再盯着前置改）。

### ③ socket 保护的成败也记账（`warp.ProtectStats`）

`VpnService.protect` 以前是**彻底静默**的：返回 false 和 true 在日志里长得一模一样。
而它的失败形态恰好是「socket 能连、能握手、跑几秒，然后一个字节都收不到」——
和这次的前置抖动外观完全重合。现在每次连接会打一行：

```
[protect] 出站 socket 排除出 VPN：成功 7，失败 0
```

累计值。失败 > 0 就等于拿到了「自环进 tun」的硬证据（会附第一次失败的地址）。

## 用例（进 CI 硬门禁，根包）

- `TestFrontFlapDetector`：逐字钉住哪两句内核日志才算「前置断了」（`stopped hearing
  back` / `Handshake did not complete`），并保证 `Sending keepalive packet`、
  `Received handshake response`、`ping-restart timeout` 这些**健康/无关**的行不会被
  误算 —— 否则「健康」会被自己的统计误判成「抖动」。
- `TestFrontWatchSummary`：没有数据时不打小结（不留噪音）；有数据时「通/总、最长连续
  失败、重握手次数」都要出现；失败必须带原因（`err` 空时用网关那句 msg）；只有命中
  原话的行才计数。

## 下一份日志要看什么

1. `[protect] 出站 socket 排除出 VPN：成功 N，失败 0` —— 失败非 0 就直接锁死方向；
2. `[front] 前置心跳 ...` 与中继 Timeout 的**时间对齐**（谁先死）；
3. `[front] 前置小结` 里的「最长连续失败」和「内核自报重握手」两个数；
4. CI 的 `frontlive.log`（`git fetch` ci-status 就有，不必等 APK）。

## 首轮复现台的实测结果（就是本次 CI，`runs/48906770248-frontlive.log`）

```
端点 8.6.112.88:2408（干净网络，无 tun、无中继）
awg-1280-ka10            通 10/10  首败 -   重握手 1  握手回应 2
awg-1280-ka10-复跑       通 10/10  首败 -   重握手 1  握手回应 2     ← 同一把钥匙连第二次
awg-1240-ka10            通 0/10   首败 0s  重握手 1  握手回应 1
awg-1280-无i1            通 10/10  首败 -   重握手 0  握手回应 1
wg-1280-ka10             通 10/10  首败 -   重握手 1  握手回应 2
```

三条结论，其中两条直接推翻了我前几轮的判断：

1. **`Retrying handshake because we stopped hearing back after 15 seconds` 是空闲期的正常
   行为，不是故障信号。** 干净网络上、探针 10/10 全通的那 45 秒里，同样出现了这条日志。
   原因是 wireguard 的 15 秒计时看的是「对端有没有发来任何包」，而 keepalive **不会**
   引发对端回应 —— 0.2.154 把 keepalive 从 25 调到 10 并没有、也不可能挡住它。
   所以 0.2.150–0.2.158 里把这句当作「前置坏了」的证据是错的（`/proxies/warp-base/delay`
   真的 Timeout 才算硬证据）。
2. **MTU 1280 → 1240 是死路**：0/10，且探针从 +0s 就开始失败。已经计划里的这一刀取消。
3. 「同一把钥匙两条会话被互踢」在干净网络下**复现不出来**（复跑 10/10）。它可能是真机
   （中国侧路径/任播）才有的效应，也可能是错的；0.2.158 的专用账号代价很小，保留。

## 还没做

- 出口 `ping-restart timeout: no packet received for 1m47s` 仍出现在**没被选中的**
  备选中继上，要确认它不会带走已选中的那条。
- MASQUE 回落：pin 过期（`different public key than what we trust in config.json`）、
  `sendmsg: operation not permitted`。
- 32 秒出口预热窗口在前置抖动时仍偏短；等心跳数据出来再定要不要「两次间隔成功的探针」。
- APK 体积 ~94 MB 待瘦身；订阅模式的真机验证还欠一轮。

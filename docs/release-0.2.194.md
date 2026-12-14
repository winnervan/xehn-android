# 0.2.194 —— 确定性失败不再重试（冷启动不再烧掉几分钟）

一个主题：**有些上游失败不该重试**。不改链路、不改选点、不动 mihomo 配置。

## 真机证据（0.2.193，冷启动那一段）

App 刚起来时本机还没有网络，代码把整条上游阶梯跑了两整轮、每轮三次重建：

```
[vpngate] 经 WARP 抓取 VPN Gate…
[vpngate] awg 上游失败：在 30s 内没有找到可用端点（试了 10 次）
[vpngate] 换 wg 再试一次上游…          → wg 上游失败：在 15s 内没有找到可用端点（试了 5 次）
[vpngate] 换 masque 再试一次上游…      → 注册失败: lookup api.cloudflareclient.com: no such host
[vpngate] 换 masque-h2 再试一次上游…   → 同样的 no such host
[vpngate] 抓取失败，换一个上游端点重建后再试一次…     ← 上面四步再走一遍
[vpngate] 抓取失败，换一个上游端点重建后再试一次…     ← 再走一遍
[engine] 刷新节点失败: …
```

等网络真的起来之后，同一条链路第一次就成功了：

```
[vpngate] 8.6.112.168:2408 握手成功，验证出口…
[tunnel] [warp] 8.6.112.168:2408 上游实测 ≈13893 KB/s，达标
```

也就是说：**链路没问题，时间全花在「对注定失败的路径反复重试」上**。
`fetchVPNGateTextWithFallback` 外层 3 次 × `dialFetchUnderlay` 内层 4 个协议
（30s + 15s + 15s + 15s）≈ 225 秒，两轮 ≈ 7 分钟。

## 两类确定性失败

### ① MASQUE(h2) 证书钉扎不匹配

```
MASQUE(h2) 建流失败：https://cloudflareaccess.com 被拒：
connect-ip: failed to send request: Connect "https://cloudflareaccess.com":
x509: no valid chains built: remote endpoint has a different public key
than what we trust in config.json
```

这是**本机 `config.json` 里钉的公钥**和 Cloudflare 当前端点对不上。换 IP、换端口、
等网络恢复都不会让它变好。同一份日志里它出现 **40+ 次**，每一次都在真花时间
（`162.159.198.13/198.66/199.78/199.129/…` 换个 IP 撞同一堵墙）。

`masquePinFailure(msg)`（纯函数）识别两种文本：

- `a different public key than what we trust`
- `cannot verify signature: algorithm unimplemented`

命中后 `rememberMasquePinFail()` 记账，`masquePinBlocked(now, failedAt)` 在
**30 分钟**窗口内让 `skipProtoNow` 跳过 `masque-h2`：

```
[vpngate] masque-h2 上游跳过：MASQUE(h2) 证书钉扎与本机 config.json 不一致（换 IP 不会变好），先不再试它
```

**只挡 h2，不挡 h3**：证据只落在 h2 上 —— 同一份日志里 h3 的失败原因是
`context canceled`（我们自己的预算到了），没有 x509 细节。宁可让 h3 继续试，
也不要因为 h2 的配置问题把一条可能能用的路一起封掉。窗口取 30 分钟而不是
进程级永久，是给「用户中途换了网络 / 换了配置」留一条出路。

### ② 本机此刻没有可用网络

```
MASQUE 注册失败: POST /reg: Post "https://api.cloudflareclient.com/v0a4471/reg":
dial tcp: lookup api.cloudflareclient.com: no such host
```

`no such host` 说明 DNS 层完全不通。这时 awg/wg/masque 用的是**同一张网**，
换协议只是重复同样的超时。`noNetworkFailure(msg)`（纯函数）识别：

- `no such host`（DNS 完全不可用）
- `network is unreachable` / `no route to host`（没有默认路由）
- `Temporary failure in name resolution`

命中后阶梯**立刻收手**，两处各落一行：

```
[vpngate] 本机此刻没有可用网络（…）：不再换协议重试
[vpngate] 本机此刻没有可用网络（…）：不再换端点重建
```

判据刻意只用**解析/路由层**的文本：业务层错误（握手超时、被拒、`AUTH_FAILED`）
不算 —— 那些恰恰是换端点可能翻盘的，上一版 0.2.191 的「429 换源」就建立在这个前提上。

## 效果

冷启动无网络时：

| | 现在 | 改后 |
|---|---|---|
| 单轮阶梯 | awg30 + wg15 + masque15 + h2 15 = 75s | awg30 + wg15 + masque15 → 收手 = 60s |
| 外层重建 | ×3 | ×1 |
| 两轮合计 | ≈450s | ≈120s |

有网络时行为完全不变（`no such host` / 钉扎错误都不出现）。

## 测试

| 用例 | 钉住什么 |
|---|---|
| `TestMasquePinFailure` | 两种钉扎文本要命中；`context canceled`、`i/o timeout`、`AUTH_FAILED`、`no such host` 都**不许**命中 |
| `TestNoNetworkFailure` | 四种解析/路由文本要命中；钉扎错误、`AUTH_FAILED`、`i/o timeout` 都**不许**命中 |
| `TestMasquePinBlocked` | 窗口边界：恰好等于 30 分钟时重新允许尝试，窗内必须跳过 |
| `TestSkipProtoNowOnlyBlocksMasque` | 只挡 `masque-h2`；`masque`(h3)、`wg`、`awg`、未知协议一律不挡；没有钉扎记录时 h2 照试 |

全部登记进 `.github/workflows/ci.yml` 的显式 `-run` 列表。

## 这一版没做

- **`awg 上游失败：在 30s 内没有找到可用端点（试了 10 次）` 不带任何原因**。
  端点握手失败走的是 `if !tn.handshake(...) { continue }`，不记 `lastErr`，
  于是聚合错误里只剩次数。要让「没有网络」在 awg 这一步就被认出来（再省 45s），
  得给 `handshake` 补一条错误回传 —— 那是改签名的事，留给下一版。
- **`Closing outdated proxy` 在连上之后仍会出现**（本轮第 2/3/4/5 次内核启动时各有
  一组）。它没有阻断本次连接（`出口测速 ≈4480 KB/s` / `verdict=ok` 都在它之后），
  所以不是本版主题；要查得先回答「谁在连上之后又调了一次 subout.Start」。

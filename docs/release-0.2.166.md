# 0.2.166 发布说明

> 一句话：**测速目标不再被内核的 fake-ip 吃掉。** `[selfcheck]` 的
> `tunnel=n/a` 从此能被真正测出来 —— 这是修 `forward_slow` 之前必须有的量尺。

## 1. 上一版（0.2.165）真机结果

**第一轮是这几轮里最干净的一次**（出口判活、无断熔、隧道有数）：

```text
[engine] 出口 IP 已补全：222.103.62.241 (KR) · Korea Telecom · AS4766 · 家宽
[vpn] 出口实测速度 ≈435 KB/s（KR家宽28）
[selfcheck] egress=435KB/s tunnel=544KB/s verdict=egress_limited
```

`tunnel=544KB/s` 第一次超过出口自测 —— 说明「出口活了当场切」和「IP 判定放宽」
这两件事都到位了。

失败轮也按 0.2.162/163 的设计工作：

```text
[tunnel] 全部 3 个候选都在 10m0s 内失败过：不丢候选，按旧顺序试但预热窗口缩到 8s
[diag] 连接结束（成功=false） 耗时=15.3s          ← 短窗
[tunnel] 前置交接后数据面未通（第 1/3 次）：Timeout
[tunnel] 前置心跳 1 失败：Timeout（连续 1 次，内核自报重握手 0 次）
[tunnel] 前置 8.6.112.103:2408 交接后不转发（第 1/2 次）：换端点重来   ← 早判，没有 2/3、3/3
```

## 2. 这一版修的：fake-ip 吃掉测速目标

真机每一轮都出现同一组：

```text
[vpn] 测速流中断：failed to connect to speed.cloudflare.com/198.19.0.5 (port 443) from /198.18.0.1 after 5000ms
[selfcheck] egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
```

**`198.19.0.5` 是内核 fake-ip 模式给域名分配的假地址**，落在 `198.18.0.0/15`
（内层 tun 是 `198.19.0.1/30`，就在这一段里）。

根因不在「测得太早」（那是上一版的猜测），在 `seedProbeSpeedIP` 的拒绝表：

```go
if v4 == nil || v4.IsLoopback() || v4.IsPrivate() || v4.IsUnspecified() { return "" }
```

Go 的 `net.IP.IsPrivate` 只覆盖 `10/8`、`172.16/12`、`192.168/16`、`fc00::/7`
—— **`198.18.0.0/15` 是 RFC 2544 基准测试段，不在里面**。于是假地址被当成
可信解析结果写进进程级的 `probeSpeedIP` 缓存，**一次坏解析污染整个进程生命周期**，
之后每次自检都打在同一个假地址上。

### 改法（`engine/warp/openvpn.go`）

新增纯函数 `unusableProbeIPv4(v4 net.IP) bool`，三类各对应一种真机必超时的地址：

| 拒绝 | 理由 |
|---|---|
| 回环 / 未指定 / 私网 | 本机或局域网，根本不是 Cloudflare |
| **`198.18.0.0/15`（fake-ip 池）** | **本版主修**：内核给域名分配的假地址 |
| 链路本地 `169.254/16`、保留段 `240/4` | 连上去必然超时 |

三处全部改走它：

- `seedProbeSpeedIP`（写缓存前）
- `lookupProbeSpeedIP` 的宿主 DNS 分支（不写缓存也要拦）
- 新增 `cachedProbeSpeedIP()`：**读缓存也校验，坏值当场清掉**

最后一条是为了「不让人重启 App 才能修好诊断」—— 读到假地址就扔，下一次
`resolveProbeSpeedIP` 会重新解析或回落 `162.159.140.220`（任播地址，TLS 仍严格校验）。

## 3. 顺带发现：这批用例从来没在 CI 跑过

`engine/warp/endpoint_speed_test.go` 里的 `TestSeedProbeSpeedIPRejectsInvalidAndPrivate`
**一直没被 CI 执行** —— `ci.yml` 的 `./warp` 那一行只列了
`TestHeuristicClass|TestResidentialASN|TestBuildWARPBaseParams*`。

也就是说：0.2.16x 之前那条校验写错，用例本来能发现，但它没跑。
本版把 `TestSeedProbeSpeedIP*|TestCachedProbeSpeedIPSelfHeals|TestUnusableProbeIPv4|TestLookupProbeSpeedIP*`
全部加进 `./warp` job。

## 4. 新增/覆盖的用例

| 用例 | 守什么 |
|---|---|
| `TestSeedProbeSpeedIPRejectsFakeIPPool` | 真机那一例逐字复刻；池外地址必须照旧放行 |
| `TestCachedProbeSpeedIPSelfHeals` | 缓存里已是坏值也要读成空并清掉 |
| `TestUnusableProbeIPv4` | 拒绝表逐条钉住；IPv6 经 `To4()` 得 nil 不许 panic |
| `TestSeedProbeSpeedIPRejectsInvalidAndPrivate` | （终于进 CI）原有口径不退化 |
| `TestLookupProbeSpeedIP*` | （终于进 CI）tunFD 生效时的取值链路 |

## 5. 没动的东西

- 出口回退判据（0.2.164 `egressLeakFor`）：同 /24 / 同国家都放行。
- 出口判死当场切（0.2.165）。
- 预热满窗 20s / 失败短窗 8s、交接探测第 1 次超时早判。
- MTU 链、三出口预渲染。

## 6. 验证方式

真机连上后，`[selfcheck]` 那一行的 `tunnel=` 应该是**具体数字**，不再是 `n/a`：

```text
[selfcheck] ep=8.6.112.x:2408 proto=awg egress=397KB/s tunnel=412KB/s verdict=ok
```

判定：

1. 不再出现 `failed to connect to speed.cloudflare.com/198.19.0.5`；
2. `tunnel=` 出现数字后，`verdict` 才能区分 `ok` / `egress_limited` / `forward_slow`
   —— 这三档就是下一版修吞吐的依据；
3. 若仍偶发 `n/a`，日志里应能看到它换成的真实目标地址（`162.159.140.220` 等），
   而不是 `198.19.x.x`。

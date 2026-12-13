# 0.2.176 发布说明

> 一句话：**0.2.175 改的是 DNS，可这一份真机日志里唯一能回答「改对了没有」的那一行
> 被限流吃掉了。** 这一版自己发 DNS 查询，把「谁接住了、答了什么、宿主栈拿到什么」
> 压成两行 `[selfcheck]`。

---

## 1. 0.2.175 真机结果

### ① 好了的部分：链路本身能跑满

```text
[selfcheck] ep=8.6.112.200:2408 proto=awg egress=1656KB/s tunnel=1364KB/s verdict=ok
[vpn] 出口实测速度 ≈1.6 MB/s（JP家宽43）
[engine] 出口 IP 已补全：61.23.152.58 (JP) · Jupiter Telecommunication · AS9824 JCOM · 家宽
```

三次连接分别 `21.9s` / `11.9s` / `16.4s` 成功；0.2.174 的 mixed-port 串行复核
`并行预热全灭：改用 mixed-port 串行复核一次` 也照常出现。出口仍然落在**家宽**
（JCOM / Asahi Net），这是硬性取舍，没有被打破。

### ② 没好的部分：DNS 仍然是坏的

```text
[selfcheck] 隧道测速失败原因：proof.ovh.net → 没有收到数据（连接: dial tcp: lookup proof.ovh.net: i/o timeout）
[vpn] 测速流中断：Unable to resolve host "speed.cloudflare.com": No address associated with hostname   ← 6 次
```

而**同一段日志里**：

```text
[tunnel] [mihomo] [TCP] 127.0.0.1:42264 --> 1.1.1.1:443 match Match using 订阅出口[openvpn-exit]
[tunnel] [mihomo] [TCP] 198.18.0.1:38450 --> dns.weixin.qq.com.cn:8080 match Match using 订阅出口[openvpn-exit~1]
```

字面 IP 与已解析域名都在通 —— 转发没坏，坏的是**名字解析**。和 0.2.171 判定一致。

### ③ 判据被限流吃掉了（这一版要解决的事）

0.2.174 抓到的那一行，是判断 `dns-hijack` 有没有接住的**唯一**证据：

```text
[tunnel] [mihomo] [UDP] 198.18.0.1:13836 --> 198.18.0.2:53 match Match using 订阅出口[openvpn-exit]
```

0.2.175 把 `198.18.0.2:53` 加进了 `hijackAddrs()`，**它到底生效了没有**，就看这行还在不在。
而这一份日志里：

```text
[log] 已省略 200 行 mihomo 明细（DNS/规则/超时连接）
```

`[UDP] … :53` 属于 mihomo 明细，`VpnLog.mustKeep` 只放 `[内核]` / `[selfcheck]` / `[出口]`
—— 于是「行没了」既可能是修好了，也可能是被过滤了。**这一版就是来消掉这个不确定性的。**

### ④ 顺带抓到的新线索：宿主栈拿到的是真实 IP

```text
[vpn] 测速流中断：failed to connect to speed.cloudflare.com/172.66.0.218 (port 443) from /198.18.0.1 (port 59738) after 5000ms
```

`172.66.0.218` 是 Cloudflare 的**真实**地址；内核 fake-ip 段是 `198.19.0.0/16`。
所以至少有一次解析**没有走 fake-ip**。同一个名字在一次会话里既报
`No address associated with hostname`（NODATA/空应答）又拿到真实 IP ——
「内核答不出」和「内核答了真实地址」两种状态同时存在，必须分开量。

### ⑤ 仍未解决：一次 51.2s 全灭

```text
[tunnel] [front] 前置小结：心跳 4/4 通（最长连续失败 0 次），内核自报重握手 2 次
[tunnel] OpenVPN 出口：中继 jp-1.21.53.5-5144 未能起来（出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）
[tunnel] OpenVPN 出口：中继 jp-138.64.213.195-56621 未能起来（出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）
[diag] 连接结束（成功=false） fd=225 goroutines=118 耗时=51.2s
```

而**下一轮同一个中继** `jp-183.76.241.248-1219` 16.4s 就通了、还跑到 1.6 MB/s。
注意这一轮预热探测用的是**字面 IP**（`http://1.1.1.1/`、`https://8.8.8.8/`），
所以不是 DNS 的账 —— 单独排队，不在这一版动（见 §5）。

---

## 2. 这一版改什么：DNS 自诊（只观测，不改链路）

### 改法

新增 `engine/warp/dns_selfprobe.go`：手写最小 DNS 查询（12 字节头 + 标签 + A/IN，
不引 `x/net/dns/dnsmessage`，不增依赖），**用普通 UDP socket、故意不 protect**，
并发问三台，再让 Go 自己的解析器（Android 上是 `getaddrinfo` → netd）解析同一个名字：

| 问谁 | 代表哪条路 |
|---|---|
| `198.18.0.2:53` | tun 网内地址 —— 真机 0.2.174 抓到宿主栈就打这里（0.2.175 才加进 hijack） |
| `1.1.1.1:53` | 下发给应用的第一个 DNS |
| `8.8.8.8:53` | 下发给应用的第二个 DNS |
| `HostStackResolve` | 宿主栈真正拿到的地址（Go 的 `lookup` 就是这条） |

日志形状（走 `[selfcheck]` 免限流通道）：

```text
[selfcheck] DNS 自诊 查询 speed.cloudflare.com：198.18.0.2:53→fake-ip 198.19.0.7/3ms · 1.1.1.1:53→无应答（超时） · 8.8.8.8:53→真实 172.66.0.218/180ms · 宿主栈→172.66.0.218
[selfcheck] DNS 自诊判读：只有公网 DNS 给了真实 IP、tun 网内那台给了 fake-ip：宿主栈实际用的是公网那两台（可接受）
```

**为什么用 `speed.cloudflare.com` 而不是 example.com**：真机上报
`No address associated with hostname` 的就是这个名字，换一个名字就失去可比性。

### 判读表（`DNSDiagnosisVerdict`，纯函数、有单测）

| 观察 | 判读 | 下一刀 |
|---|---|---|
| `198.18.0.2:53` 无应答 | hijack 没接住 tun 网内 DNS | 0.2.175 的 hijack 表项没生效，查询被当普通 UDP 进出口 |
| 同上，但宿主栈能解析 | 包没进 tun，宿主栈走了别的路 | 先修「包有没有进 tun」 |
| 接了但回真实 IP | fake-ip 没生效 | 查 `enhanced-mode` / `fake-ip-filter` |
| 接了但 NODATA | 内核不给 A | 查 fake-ip 是否对整个域名生效 |
| 接了但 rcode≠0 | 上游答不出 | 查内核 `nameserver` / DoH |
| 答了 fake-ip 而宿主栈拿不到 | 宿主栈没走 tun DNS | **Kotlin 侧**：`addDnsServer` / 排除自身 / 主机路由 |
| 全绿 | DNS 这条链正常 | `tunnel=n/a` 不许再记在 DNS 账上 |

`/selfcheck` 里放在**测速之前**（并发 2.5s、上限 4s）：测速那 12 秒里最常挂的就是 DNS，
先问一遍，测速失败时旁边已经有答案。

---

## 3. 新增硬门禁用例（已同步 `ci.yml`）

`engine/warp/dns_selfprobe_test.go`

| 用例 | 守什么 |
|---|---|
| `TestDNSProbeQueryEncoding` | 组包字节逐个钉住（写错一个字节 = 「无应答」，和 hijack 没接住无法区分） |
| `TestDNSProbeResponseParsing` | CNAME + 压缩指针 + A 混排（真机应答就是这个形状） |
| `TestDNSProbeDetectsFakeIP` | fake-ip / 真实 IP / 空应答 / NXDOMAIN / 超时 五种措辞不许混 |
| `TestDNSProbeAgainstLocalServer` | 真跑一次 UDP 往返：组包 → 发送 → 校验事务 ID → 解析 |
| `TestDNSDiagnosisVerdict` | 五种观察 → 五句不同的下一刀，判错就等于没做 |
| `TestFormatDNSDiagnosisKeepsHostStack` | 宿主栈那一项不许丢（最关键的那组对照） |

---

## 4. 没动的东西

- `dns-hijack` 表项（0.2.175 的 `198.18.0.2:53`）—— 判定依据还没拿到，盲改会把能用的场景一起弄坏
- `tunnelProbeTargets`（0.2.170/0.172）、测速预算、`selfcheckDelay`
- 前置抖动改判换端点（0.2.169）、探针换 ASN（0.2.168）、重握手摘端点（0.2.167）
- 出口回退判据 / 熔断闩锁 / mixed-port 串行复核（0.2.164/165/174）
- `minSdk = 23`、MTU 1280 / 出口 1192 / tun 1160

---

## 5. 验证方式

下一份日志里找准这两行：

```text
[selfcheck] DNS 自诊 查询 speed.cloudflare.com：…
[selfcheck] DNS 自诊判读：…
```

- **判读是「DNS 这条链正常」** → 剩下的 `tunnel=n/a` 去查测速目标，别查 DNS；
- **判读是「hijack 没接住」** → 0.2.177 做 `dns.listen` 绑定 + 把 `198.18.0.2` 落成 tun 自己的地址；
- **判读是「宿主栈没走 tun DNS」** → 0.2.177 改 Kotlin 侧下发/排除逻辑；
- **判读是「fake-ip 没生效」** → 0.2.177 查 `enhanced-mode` / `fake-ip-filter`（`speed.cloudflare.com` 不该被放行）。

还有一条单独排队的：§1⑤ 的 `51.2s` 全灭（字面 IP 探测、前置心跳全通、下一轮同一中继就好）。
它不是 DNS，等 DNS 这条收口后单独开一版。

---

## 附：这一版为什么只加观测

0.2.171 加原因、0.2.172 加后缀、0.2.175 加 hijack 表项，三轮都在动同一处，
每轮都要等一次真机才知道有没有用 —— 因为**唯一的证据行是 mihomo 明细**，
而明细默认被丢掉。在拿到「谁接住了、答了什么」之前再改链路，
只会把「DNS 坏」换成「DNS 坏 + 不知道改坏了什么」。
这一版把观测补成一等公民（免限流、有判读、有单测），下一版才有得改。

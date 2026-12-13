# 0.2.172 发布说明

> 一句话：**0.2.171 的原因行把 DNS 钉死了：`lookup … i/o timeout`。
> 这一版去掉一个从来没成过的测速目标，并把 DNS 失败与链路失败分开说。**

## 1. 上一版（0.2.171）真机结果：原因行起效了

```text
[selfcheck] 隧道测速失败原因：cachefly.cachefly.net → 没有收到数据（连接: dial tcp: lookup cachefly.cachefly.net: i/o timeout）
[selfcheck] ep=8.6.112.168:2408 proto=awg egress=openvpn(未测速) tunnel=n/a verdict=tunnel_unreachable
```

**`lookup … i/o timeout` = 宿主栈域名解析超时。** 这和「IP 通不通」「隧道转不转发」
是三件完全不同的事，而旧日志只有 `tunnel=n/a` 一个词。

同一份日志里的对照：

```text
[vpn] 测速流中断：failed to connect to speed.cloudflare.com/162.159.140.220 (port 443) … after 5000ms
[tunnel] [mihomo] [TCP] 198.18.0.1:53100 --> 1.1.1.1:443            ← 字面 IP 一行接一行全通
```

- `162.159.140.220`（字面 IP）→ 超时
- 域名 → `lookup` 超时
- `1.1.1.1:443` → 通

也就是说：**这一轮既解析不出域名，也连不上 speed.cloudflare.com 那两个 IP，
但隧道对别的目标是能转发的。**

## 2. 这一版改什么

### ① 去掉 `cachefly` —— 它从来没成过

0.2.171 真机上它在 DNS 上就 `i/o timeout`，而每个目标要占 8 秒预算。
两个源都失败时第三个几乎不可能翻盘，留着一个「从来没成过」的目标只会拖长 `[selfcheck]`。

现在只剩两个：

| 顺序 | 目标 | 说明 |
|---|---|---|
| ① | `speed.cloudflare.com/__down?bytes=20000000` | 有已验证字面 IP 的快路 |
| ② | `proof.ovh.net/files/10Mb.dat` | 0.2.110 唯一在真机跑出过 3.4 MB/s 的源 |

### ② 原因里直接把「DNS 坏了」标出来

```go
if strings.Contains(lastWhy, "lookup ") || strings.Contains(lastWhy, "no such host") ||
    strings.Contains(lastWhy, "i/o timeout") {
    lastWhy += "（DNS：宿主栈解析域名超时 —— 这条坏了时所有「用域名」的功能都会失败，" +
        "不只是测速；先用 1.1.1.1:443 这类字面 IP 验证隧道是否在转发）"
}
```

原样带出去会被读成又一次「链路慢」，而它实际意味着**预注册、应用内的域名全都会失败**
—— 这比测速失败严重得多，必须在日志里一眼看出来。

## 3. 新增/收紧的用例

| 用例 | 守什么 |
|---|---|
| `TestTunnelProbeTargetsFallBack` | 目标数 ≥2；首个必须是 `probeSpeedHost`；每个目标带绝对路径；**且不许再留 cachefly** |

## 4. 没动的东西

- 前置抖动改判换端点（0.2.169）、探针换 ASN（0.2.168）
- 前置重握手摘端点（0.2.167）、fake-ip 拒绝表（0.2.166）
- 出口判定与自愈（0.2.161/162/164/165）
- 隧道测速多源回退的**结构**（0.2.170/171）

## 5. 下一版要打的：宿主栈 DNS

这是现在唯一剩下的硬伤，而且影响面比「慢」大得多：

| 症状 | 证据 |
|---|---|
| 域名解析超时 | `lookup cachefly.cachefly.net: i/o timeout` |
| 预注册失败 | `read tcp 198.18.0.1:34622->198.18.0.37:443: software caused connection abort` |
| `tunnel=n/a` | 现在两条目标一条要 DNS、一条的 IP 这一轮不通 |

已知事实与未知：

- `subout/config.go` 里 `dns-hijack: ["1.1.1.1:53","8.8.8.8:53"]`、`enhanced-mode: fake-ip`、
  `fake-ip-range: 198.19.0.1/16` 都写了；
- 但内核日志 `[TUN] … dns mode: ` **后面是空的**；
- 而且 `198.18.0.37` 这个地址既不在内核 tun 的 `198.19.0.1/30`，也不在系统 tun 的
  `198.18.0.1/30` —— 它落在 `198.18.0.0/15` 里，来源需要确认。

下一版先确认「宿主栈发往 1.1.1.1:53 的查询到底有没有进 mihomo」
（判据：日志里该有 `[UDP] 198.18.0.1:xxxxx --> 1.1.1.1:53`），再决定是改路由还是改 dns-hijack。
盲改会把现在能用的场景一起弄坏。

## 6. 验证方式

```text
[selfcheck] 隧道测速失败原因：… （DNS：宿主栈解析域名超时 —— …）
```

判定：

1. 出现带 `（DNS：…）` 的原因 → 确认是宿主栈 DNS，下一版按 §5 处理；
2. 若原因是 `failed to connect to <ip>` 且**没有** DNS 后缀 → 是那个 IP 这一轮不通；
3. 若 `tunnel=` 出数字 → 说明这一轮 DNS 和 IP 都好，`verdict` 直接可用。

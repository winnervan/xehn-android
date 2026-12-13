# 0.2.171 发布说明

> 一句话：**`tunnel=n/a` 有四种完全不同的原因，日志里一个都没写。**
> 这一版让 `[selfcheck]` 直接说出是哪一种。

## 1. 上一版（0.2.170）真机结果

### ① 多源回退生效了，`verdict=ok` 也出现了

```text
[selfcheck] ep=8.6.112.159:2408 proto=awg egress=1115KB/s tunnel=498KB/s verdict=forward_slow
[vpn] 出口实测速度 ≈1.1 MB/s（JP家宽46）
[tunnel] [mihomo] [TCP] 198.18.0.1:35206 --> 162.159.140.220:443   ← 字面 IP 这条路能走
```

连接成功率继续改善：`8.4s` / `20.3s` / `32.5s` 三轮全部连上，
`[front] 前置重握手 6 次（阈值 6）… 摘掉端点 8.6.112.11`、`前置 X 本轮不成立（第 1/2 次）：换端点重来`
这些 0.2.167 / 0.2.169 的机制都在按设计工作。

### ② 但暴露出真正的元凶：**宿主栈 DNS 挂了**

```text
[vpn] 测速流中断：Unable to resolve host "speed.cloudflare.com": No address associated with hostname
```

**同一份日志里出现了 7 次**（`No address associated with hostname`）。同一时刻：

```text
[engine] 预注册失败：… read tcp 198.18.0.1:34622->198.18.0.37:443: read: software caused connection abort
```

`198.18.0.37` 是**内核分配给域名的 fake-ip**。而 `[dns] 防泄漏：下发 1.1.1.1,8.8.8.8`
说明系统 DNS 指向那两个地址、且装了主机路由强制走隧道 —— 也就是说宿主栈的 DNS
查询要走 `dns-hijack: ["1.1.1.1:53", "8.8.8.8:53"]` 交给内核的 fake-ip 中间件应答。

**这一轮它没应答成功**，于是：
- 所有「用域名」的东西都失败（测速、预注册、应用里的域名）；
- 而「用字面 IP」的 `1.1.1.1:443` 一行接一行全通。

这就是「连上了但某些东西打不开」的真面目，也是 `tunnel=n/a` 的直接原因 ——
0.2.170 的回退目标里第 2、3 个（`proof.ovh.net` / `cachefly`）**都要 DNS**，
DNS 一挂，三条目标只剩字面 IP 那条能试。

## 2. 这一版改什么：把失败原因写进日志

`tunnel=n/a` 这一个字符串底下藏着四种完全不同的情况，下一刀完全不同：

| 原因 | 日志表现 | 下一刀 |
|---|---|---|
| ① 宿主栈 DNS 挂 | `Unable to resolve host` | 修 dns-hijack / fake-ip 应答 |
| ② 字面 IP 这一轮不通 | `failed to connect to <ip>` | 换 IP |
| ③ TLS 被拦 | 证书 / handshake 错误 | 换目标 |
| ④ 隧道真没转发 | 连上但读不到字节 | 修转发 |

而 0.2.170 两轮 `n/a` 里**一个字的原因都没有**，只能靠人肉翻 900 行日志猜。

### 改法

`measureSystemTunnelBpsWithReason` 逐条目标跑，失败时把「哪个目标 + 什么错」带出来：

```text
[selfcheck] 隧道测速失败原因：speed.cloudflare.com → connect: context deadline exceeded
```

`speedProbePathViaTO` 本来就返回 `(bps, why)`，只是旧代码把 `why` 丢掉了
（`bps, _ := ...`）。这一版把它接上，并新增导出壳
`ProbeSystemTunnelBpsWithReason`，由 `selfcheck.go` 打进日志。

`measureSystemTunnelBps` 保留原签名（只返回数字），内部转发到新函数 ——
所以 `DiagSystemTunnelSpeed` 那条一次性诊断路径行为不变。

## 3. 新增硬门禁用例（已同步 `ci.yml`）

`engine/warp/diag_reason_test.go`

| 用例 | 守什么 |
|---|---|
| `TestMeasureTunnelBpsReportsReason` | 拨号必然失败时必须给出非空原因（0.2.170 的教训） |
| `TestMeasureTunnelBpsViaReasonIsTargetScoped` | 测到数就不许带原因；测不到必须带原因 |

## 4. 没动的东西

- 测速目标列表（0.2.170：cloudflare → proof.ovh → cachefly）
- 前置抖动改判换端点（0.2.169）、探针换 ASN（0.2.168）
- 前置重握手摘端点（0.2.167）、fake-ip 拒绝表（0.2.166）
- 出口判定与自愈三件套（0.2.161/162/164/165）

## 5. 验证方式

下一份日志里，`tunnel=n/a` 旁边应该多出一行：

```text
[selfcheck] 隧道测速失败原因：<目标> → <具体错误>
```

判定：

1. 若原因是 `Unable to resolve host` → 确认是宿主栈 DNS，下一版打 `dns-hijack` / fake-ip；
2. 若原因是 `failed to connect to 162.159.140.220` → 是那个字面 IP 这一轮不通，加更多 IP；
3. 若原因是证书类 → 换目标；
4. 若「连上但读不到字节」→ 才是真的转发问题，那时 `forward_slow` 才轮到修。

---

## 附：这一版为什么不去直接修 DNS

`dns-hijack: ["1.1.1.1:53", "8.8.8.8:53"]` + `enhanced-mode: fake-ip` + `fake-ip-range: 198.19.0.1/16`
的配置是齐的（`subout/config.go`），而日志里 `[TUN] Tun adapter listening at: tun0(fd=5)([198.19.0.1/30],[]), … dns mode: `
的 `dns mode:` **是空的**。这一处到底是 mihomo 只是没打印、还是 hijack 真没生效，
在拿到「失败原因」这一行之前无法区分 —— 盲改可能把现在能用的场景一起弄坏。
先用一版把观测补上，下一版再动。

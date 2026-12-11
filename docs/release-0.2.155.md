# 0.2.155 · 「连上之后 2–4 秒被整份替换」：这次不再只是记日志，而是挡住它

## 0.2.154 留下的悬念

0.2.154 把 keepalive 25 → 10（`warpBaseKeepalive`），理由很硬：mihomo 的 wireguard
连续 15 秒收不到对端字节就重握手，而 keepalive 25 秒永远赶不上这个阈值，于是每 15 秒
必然重握一次，正在拨号的中继全部作废。

同一版还加了一条**带调用点**的日志，准备抓另一个老问题：

```
[内核] 已在运行，本次 Start 会整份替换配置（已建立的出口链路会被关闭）：warpbackend.go:2841
```

因为 `Closing outdated proxy [warp-base]` / `[openvpn-exit~x]` 只有一个来源 ——
内核已经在跑时又来了一次 `subout.Start` → `hub.ApplyConfig`，整份配置被替换。
真机上它每次都在「连上之后 2–4 秒」出现，紧跟着出口测速 `Read timed out`、
`tunnel_unreachable`。

## 这一版的做法：不猜调用方，先把它挡在门口

光靠日志等于把用户当测试员 —— 下一份日志才可能指名道姓，而那一轮连接已经废了。
所以 0.2.155 改成「结构性防守」，两条规则都在 `subout.Start` 里：

### ① 同一份配置，什么都不做

```go
if skipIdenticalReload(running, hasApplied, appliedFP, fp) {
    log.Infoln("[内核] 配置与当前生效的一致，跳过整份替换（不重建出站）")
    return nil
}
```

`appliedFP` 是**当前真正生效**的那份 YAML 的 sha256，在 `hub.ApplyConfig` 成功之后
才写入。指纹用整段文本逐字节算，不做「看着差不多」的结构比较：上层每次都会重新
渲染 YAML（端口、tun fd、路径都写死在文里），宁可多替换一次，也不能因为宽松比较
把真正的变更吞掉 —— 那会表现成「界面停在上一轮的出口上」。

为什么这是**功能要求**而不是优化：`ApplyConfig` 会关掉所有出站再重建，连前置的
wireguard 设备都会重建，于是刚连上的链路要重新握手，正在跑的中继全部作废。

### ② 连接刚建立：真变更也要挡

```go
if running && hasApplied && withinProtectWindow(time.Now(), protectUntil) {
    log.Warnln("[内核] 连接刚建立（保护期内），忽略这次整份替换：%s", startCaller())
    return nil
}
```

`ProtectEstablished()` 在**出口数据面验证通过之后**调用（`startNativeWARPOpenVPNKernel`
和订阅模式的 native egress 两条路都调），保护期 20 秒：覆盖「连上 → 补全出口 IP →
首次测速」这一段（真机出问题是 2–4 秒），又不至于让用户中途切配置长时间失效。

解除保护只有两个入口，都是**显式意图**：

- `subout.Stop()`：内核都关了，保护期自然作废；
- `subout.NewAttempt()`：`connectNativeOpenVPNWARPMode`、`StartSubMode`、
  `Engine.SetSubExit` 三个连接入口各调一次。

这一步是必须的 —— 保护期绝不能变成「点连接没反应」。用户点一次连接，那一轮就必须
允许把内核整份换掉。

被挡下的那次调用会把 `文件:行号` 打进日志，所以下一个 bug 仍然能被点名：
`[内核] 连接刚建立（保护期内），忽略这次整份替换：warpbackend.go:2841`。

## 用例（已进 CI 硬门禁）

`engine/subout/mihomo_dedup_test.go`：

- `TestConfigFingerprintDistinguishesReloads`：换端点 / 换出口名 / 换 tun fd /
  换 keepalive / 多一个空格，五种都必须算出**不同**指纹 —— 指纹太松会跳过真正的
  变更，太严（比如带时间戳）等于没去重。
- `TestSkipIdenticalReload`：只有「内核在跑 + 有生效记录 + 指纹相同」三条同时成立
  才跳过；缺任一条就不许跳过（否则第一次 Start 会被吞掉，内核留在「没起来」）。
- `TestProtectWindowBounds`：保护期边界。**零值必须表示「不保护」** —— 时间比较写反
  会让内核被永久锁死，症状就是「点连接没反应」。

## 顺带

- `startCaller()` 抽成函数（原来在 `Start` 里内联），`runtime.Caller(2)` 取
  `Start` 的调用者；日志格式不变。
- 全文件过了 `gofmt`：仓库里几处结构体字面量早就不齐（`UnderlayProto` 那几块），
  这一版顺手对齐，纯空白改动。

## 还没解的两件事

- **前置端点质量**：0.2.154 日志里前置测速能到 15 MB/s，但同一轮三个中继全部
  「出口在 32s 内没能开始转发」。如果 0.2.155 之后仍然出现，说明问题不在重配，
  而在 `8.6.112.x:2408` 这类第三方 awg 端点本身在丢 keepalive，
  下一步是「连续两次 `Handshake did not complete` 就主动换端点」（前置端点切换，
  不是换中继）。
- **MASQUE 回落**：`x509: … different public key than what we trust in config.json`
  （pin 过期）与 `sendmsg: operation not permitted`（h3）仍在。

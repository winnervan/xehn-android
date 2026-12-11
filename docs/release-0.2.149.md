# 0.2.149 · 「出口是中国电信」其实是我量错了地方

## 真机（2026-12-11 18:2x，0.2.148）

```
[tunnel] OpenVPN 出口：中继 jp-138.64.83.11-23828 预热通过（第 1 个候选先到）
[diag]   连接结束（成功=true）耗时=18.6s
[vpn]    出口实测速度 ≈1.9 MB/s（JP家宽17）
[engine] 出口 IP 已补全：116.18.91.65 (CN) · Chinanet GD · AS4134 · 家宽
```

隧道是好的（1.9 MB/s、OpenVPN handshake complete、warp-base 最终也握手成功），
但「出口 IP」显示成中国电信 —— 于是看起来像回退到直连。

## 真相：这个 IP 是**本机**的

`Engine` 在连接成功后调的是 `go e.fetchExitMeta(0)`。

`proxyPort=0` → `subout.FetchEgressInfo` 里 `tr.Proxy` 不设置 → 请求**从本机直接发出去**
→ 查回来的当然是你自己的公网 IP（116.18.91.65 = 广东电信）。

这不是「泄漏」，是**测量口径错了**。同一个错误从 0.2.100 就在，正好和这几轮的
「假家宽」告警、熔断逻辑互相印证，把排查方向带偏了。

## 改法

1. **经隧道查**：`fetchExitMeta(e.egressProbePort())`。原生 OpenVPN 出口时返回
   warp 后端记下的 mixed-port，请求经 `openvpn-exit` 出去，查到的才是真出口。
2. **宁可空着也不写错**：拿不到代理端口且出口是 openvpn 时直接跳过并打日志：

   ```
   [engine] 出口信息跳过：拿不到隧道内代理端口，直连查回来的是本机 IP，不能当出口
   ```

   界面会停在「获取中…」，而不是显示一个假的中国电信。

## 顺带说明

- 0.2.138 的泄漏熔断之所以没触发，也是因为这条路径**从来没有真正比对过**；
  `markNativeEgressReady` 自己那次查询（走 mixed-port）才是可靠的那一条。
- `awg: transport packet lined up with another msg type` 在 0.2.148 里又出现了 3 次，
  但随后 `Received handshake response` 成功 —— 说明它是**抖动警告**而非致命错误；
  真正致命的是 `Handshake did not complete`。

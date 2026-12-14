# 0.2.195 —— 别把「中继起不来」算成账号坏了

一个主题：账号重置兜底的**判据**。不改选点、不改链路、不动窗口。

## 真机证据（0.2.193，2026-12-15 05:xx）

一次会话里连着丢了三次本地 WARP 账号，而每一轮的**前置心跳都是通的**：

```
[tunnel] [front] 前置小结：心跳 4/4 通（最长连续失败 0 次），内核自报重握手 0 次
[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发
         （最后一个错误：出口在 20s 内没能开始转发: Timeout → http://1.1.1.1/）

[tunnel] [front] 前置小结：心跳 3/3 通（最长连续失败 0 次），内核自报重握手 0 次
[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发
         （最后一个错误：出口在 8s 内没能开始转发: Timeout → https://1.1.1.1/cdn-cgi/trace）
[tunnel] 连续 2 次连接失败，已重置本地 WARP 账号；下次连接会自动重新注册
```

`心跳 4/4 通` 已经证明账号是好的 —— 账号坏了连握手都握不上，轮不到心跳去通。
失败的明明是 OpenVPN 中继的数据面。

## 根因：一个字之差

`warpbackend.go` 里排除清单写的是：

```go
!strings.Contains(err.Error(), "OpenVPN 节点")   // ← 永远匹配不上
```

而实际错误文本是 **「OpenVPN 中继」**（`egress_native_openvpn_connect.go:802`：
`试了 %d 个 OpenVPN 中继都没能开始转发`）。

于是「中继起不来」被记成「账号失败」，连续两次就删掉本机账号缓存、下次重新注册
一台新设备 —— 正是那段注释自己警告过的症状：

> 节点出口（OpenVPN / Psiphon）连不上是节点或网络的事，算到账号头上就会
> 「每次启动都在重新注册」一台新设备（真机日志：4 次固定节点失败之后账号被删掉）。

注释写对了，代码没跟上。措辞从「节点」改成「中继」时，这条排除被静默废掉了。

## 改法

判据收成纯函数 `accountRelatedFailure(msg, canceled)`（`engine/account_failure.go`），
排除词列成一张表，每种都对应一种**已经证明账号没问题**的失败形态：

| 排除词 | 为什么不该算账号 |
|---|---|
| `OpenVPN 节点` / `OpenVPN 中继` | 节点自己的事，两种措辞都收 |
| `Psiphon` | 赛风出口自己的事 |
| `可用端点` | 外层已上线，只是内层端点没握上 |
| `没能开始转发` | 数据面没起来，与账号无关 |
| `没有可用的 OpenVPN` | 候选池空 |

`errTunEstablish` 与 `context.Canceled` 仍在调用点单独挡（tun 建不起来说明隧道已通；
用户点断开的 `canceled` 更不该算）。兜底本身照旧：连续两次真的账号类失败才删缓存。

## 测试

| 用例 | 钉住什么 |
|---|---|
| `TestAccountRelatedFailureOpenVPNRelayIsNotAccount` | 三种窗口（20s/8s/8s）的真机原文都不计入；旧判据唯一能匹配的「没有可用的 OpenVPN 节点」也不计入 |
| `TestAccountRelatedFailureStillCatchesRealAccountIssues` | 真正与账号有关的失败（握手被拒、注册 403、凭据被注销）必须仍计入 —— 否则兜底就废了 |
| `TestAccountRelatedFailureIgnoresCancel` | 用户点断开的 `canceled` 永远不计入，且优先于文本判据 |

全部登记进 `.github/workflows/ci.yml` 的显式 `-run` 列表。

## 这一版没做（已在本轮日志里确认，但都不是账号的事）

- **`Closing outdated proxy` 不是故障**。上一版把它记成「出口掉线」是错的 ——
  这份日志给出了反证：那组日志之后紧接着

  ```
  [engine] 出口 IP 已补全：118.240.250.95 (JP) …
  [engine] 出口测速（经 mixed-port 127.0.0.1:43847）≈6341 KB/s
  [vpn] 出口实测速度 ≈6.2 MB/s（JP家宽41）
  ```

  而且全程没有任何一行 `[内核] 已在运行，本次 Start 会整份替换配置` —— 说明它
  **不是**我们调 `subout.Start` 触发的热重载。关掉的是 `openvpn-exit~1` / `~2`
  这两个**预渲染的备选中继**（`nativeOpenVPNEgressWithAlts` 的设计：切换靠
  `PUT /proxies/订阅出口`，不重建配置），真正在用的 `openvpn-exit` 不受影响。
- **一次成功、三次失败、成功那次耗时 48.5s**。失败的形态都是「中继没能开始转发」
  而前置健康，说明问题在候选池质量而非本机。这条需要更多样本才有结论，先不动。
- **`awg 上游失败：在 30s 内没有找到可用端点（试了 10 次）` 不带原因**：
  `tn.handshake` 失败不记 `lastErr`，要改签名才能把原因带出来。

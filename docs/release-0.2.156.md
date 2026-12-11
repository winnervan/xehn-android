# 0.2.156 · 保护期被「先 Stop 再 Start」绕过；诊断日志又被限流吃掉

## 0.2.155 真机日志说明的两件事

用户装 0.2.155 后连了一次，第二轮成功（12.4 s，出口 183.76.241.248 JP · ASAHI）。
但第一轮和第二轮之间那个老问题**一模一样**地复现了：

```
[engine] 出口 IP 已补全：183.76.241.248 (JP) · ASAHI · AS4685 · 共享代理
[selfcheck] … verdict=tunnel_unreachable
[mihomo] Closing outdated proxy [openvpn-exit~2] / [~1] / [openvpn-exit]
[mihomo] Closing outdated proxy [warp-base]
[mihomo] [WG](warp-base) Device closing … Device closed
[vpn] 测速流中断：Unable to resolve host "speed.cloudflare.com"
[vpn] 出口测速没拿到数据（DNS 或测速端点不可达），本次不换点
```

注意最后两行：前置 wireguard 设备被关掉之后，**DNS 整个没了**，测速连域名都
解析不出来，于是「不换点」。也就是说这一下不只是「测速失败」，它把这一轮的
出口判定也一起废了。

### 凶手一直没被点名的原因

`Closing outdated proxy` 只有一个入口：`subout.Start` → `hub.ApplyConfig`
（全仓库 grep 只有这一处）。所以 0.2.155 加的「保护期 / 指纹去重」本该拦住它，
可日志里那两条新提示**一次都没出现**。两个原因叠在一起：

1. **诊断行被限流吞了**。0.2.155 的提示走 mihomo 的 logger → 被包成
   `[mihomo] [内核] …`，正好落在 15 行 `[WG]` 握手流水那一秒里，被
   `上一秒省略 15 行` 冲掉 —— 唯一能指出凶手的一行就这么没了。
2. **保护期只在 `running` 时生效**。于是「先 `Stop()` 再 `Start()`」这种重启写法
   直接绕过保护期：`Stop()` 把 `running` 置 false，保护期条件就不成立了。

## 这一版

### ① 保护期不再看 `running`

```go
func protectBlocksReload(now, until time.Time, prev, next [32]byte) bool {
	return withinProtectWindow(now, until) && prev != next
}
```

只看两件事：**在窗口内** + **配置真的不一样**。`Stop()` 也不再清 `protectUntil`
（0.2.155 会清），解除保护只有一个入口 `NewAttempt()` —— 三个连接入口
（`connectNativeOpenVPNWARPMode` / `StartSubMode` / `Engine.SetSubExit`）各调一次。
用户点连接就一定换得成配置，重启式重配则一定换不成。

### ② 诊断行免限流

`VpnLog.mustKeep(line)`：含 `[内核]` 或前缀 `[selfcheck]` 的行与崩溃标记同级，
**免限流、免 mihomo 明细过滤**。

这里有个坑写下：内核日志会被 `subout` 的 log pump 统一加一层 `[mihomo] ` 前缀，
所以判断必须用 `contains("[内核]")` 而不是 `startsWith` —— 用 startsWith 等于没改，
而且不会报错，只会「下一份日志里依然什么都没有」。

## 用例

`TestProtectBlocksReloadIgnoresRunning`（已进 CI 硬门禁）钉住四条：

- 保护期内换一份不同配置 → 必须挡；
- 同一份配置 → 必须放行（交给指纹去重）；
- 保护期已过 → 必须放行；
- **`Stop()` 之后的状态（`appliedFP` 为零值、窗口未过）→ 必须挡**
  （这就是「先 Stop 再 Start」绕道的那种情形）。

## 下一份日志要看什么

如果保护期生效，连接后应该看到（且不会再被限流吞掉）：

```
[mihomo] [内核] 保护期：忽略这次整份替换（配置变了但不许现在换）：warpbackend.go:NNN
```

行号就是凶手。如果这行出现但 `Closing outdated proxy` 仍然跟着出现，那说明还有
第二条路在动内核（例如 mihomo 自己被 REST 触发重载），下一步查 `route.ReCreateServer`。
如果这行不出现、`Closing outdated proxy` 也不出现了，那就是修好了 —— 这时该看
的是「出口测速能不能拿到数据」。

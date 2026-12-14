# 0.2.192 —— 出口测速改走本地 SOCKS（修 fake-ip 只活一条流）

一个主题：**出口测速的口径**。不改链路、不改选点策略、不动 mihomo 配置。

## 真机证据（0.2.191，同一次会话两轮都在犯）

第一轮连上之后，四秒之内连打四行同样的话：

```
[vpn] 测速流中断：failed to connect to speed.cloudflare.com/198.19.0.8 (port 443)
      from /198.18.0.1 (port 54012) after 5000ms
[vpn] 测速流中断：… /198.19.0.8 (port 54022) …
[vpn] 测速流中断：… /198.19.0.8 (port 54030) …
[vpn] 测速流中断：… /198.19.0.8 (port 42412) …
[vpn] 出口实测速度 ≈141 KB/s（US家宽01）
```

第二轮同样：

```
[vpn] 测速流中断：failed to connect to speed.cloudflare.com/198.19.0.8 (port 443) …（×6）
```

`198.19.0.8` 不是 Cloudflare 的地址，是**内核的 fake-ip**（fake-ip 池就是
`198.18.0.0/15`，tun 侧那台是 `198.19.0.1/30`）。整件事是这么坏的：

1. App 侧用 Java `URL("https://speed.cloudflare.com/__down?bytes=…")` 直拨域名；
2. 宿主栈（本进程的 socket 不 protect）去解析，被 `dns-hijack` 塞回一个假地址；
3. 谁也不知道 `198.19.0.8` 该映射回谁 —— 连接挂 5 秒超时；
4. 4 条流里只剩一两条活下来 → 量到的是**单流**吞吐 → 读数偏低一个档；
5. 这个偏低的数字被 `setEgressSpeed` 喂给 `[selfcheck]` 当 egress 基线，
   于是好节点被判成 `verdict=egress_limited`，还会被 `NodeSpeedStore` 记住，
   下一轮用来排序。

## 改法

新增 `warp.MeasureViaLocalSocks`（`engine/warp/socks_speed.go`）：经**本地 SOCKS
（经 WARP + 出口）**拨 `speed.cloudflare.com:443`，域名交给内核自己解析。

- SOCKS5 的 `ATYP=域名`（`dialViaSOCKS` 走 `golang.org/x/net/proxy`），
  **永远不会产生 fake-ip**；
- 这条路就是出口节点真实要跑的那一段，和「用户经 tun 访问外网」同源；
- 复用已有的 `speedProbeViaTO`：4 流、800ms 预热、2s 稳态窗口，口径与
  `[selfcheck]`、`measureSystemTunnelBps` 完全一致，不再各说各话。

地址口径单独抽成纯函数 `socksAddrUsable`：只认 `host:port` 且端口 > 0。
引擎没连上时会填 `127.0.0.1:0`，拿它去拨只会立刻失败、日志里多一条噪音。

接线（App 侧 `measureExitBps` 的第一步）：

```
val viaEngine = EngineBridge.measureEgressViaLocalSocks(this@WarpVpnService)
if (viaEngine > 0) return@withContext viaEngine
…（原来的 Java 多流实现保留为兜底：引擎这条路测不出来时还能给个数）
```

保留旧实现是有意的：SOCKS 监听在「仅节点 / 订阅」模式下可能不是这条路的出口；
引擎返回 0 就退回原逻辑，行为不变。原来的代码一行没删。

## 硬性闸门

- 引擎返回 0 → 退回原 Java 实现，绝不当成「0 KB/s 的节点」去换点。
- `[vpn] 出口测速没拿到数据（DNS 或测速端点不可达），本次不换点` 这条判据不变。
- 测速失败不影响已建立的连接（`EngineBridge` 侧 `runCatching` 兜住）。

## 测试

| 用例 | 位置 | 钉住什么 |
|---|---|---|
| `TestSocksAddrUsable` | `warp/socks_speed_test.go` | `"127.0.0.1:0"`、空串、无端口、非数字端口一律判不可用；首尾空格要裁掉 |
| `TestMeasureViaLocalSocksRejectsBadAddr` | 同上 | 地址不可用时立刻返回 `(0, 原因)`，不去拨 |
| `TestMeasureEgressViaLocalSocksWithoutSession` | `engine/socks_speed_test.go` | 零值 `Engine` 上没有会话时返回 0，不 panic、不阻塞 |

三个都登记进了 `.github/workflows/ci.yml` 的显式 `-run` 列表（不在列表里的用例
根本不会执行）。

## 这一版没做

- **三跳出口同时 `ping-restart timeout`**（真机第二轮：`openvpn-exit` /
  `~1` / `~2` 在 1m31s–1m48s 时全部停止收包，会话仍显示 connected）。
  属「出口全灭后的判死与自愈」，和本版主题不同，留给下一版单独做。
- **首轮 `AUTH_FAILED`**：真机原文 `第 1 次凭据被拒（AUTH_FAILED）` 之后
  手写重试就通了。这条是 TLS + 服务器拒绝的固有耗时，不是重试逻辑缺位。

# 0.2.146 · awg 参数回到「引擎验证过的四个键」

## 0.2.139 那个判断是错的，这版纠正

0.2.139 我把 `amnezia-wg-option` 的 `h1..h4` 从 `1/2/3/4` 改成 `1234567/…`，
理由是「与 WireGuard 真实消息类型重合」。真机 0.2.145 的日志证明**这个推理错在方向上**：

```
[tunnel] [WG](warp-base) UAPI: Updating init_packet_magic_header
[tunnel] [WG](warp-base) UAPI: Updating transport_packet_magic_header
[tunnel] [WG](warp-base) peer - Handshake did not complete after 5 seconds, retrying (try 2 … 15)
```

- `transport packet lined up with another msg type` 这条警告**消失了**（所以那半边判断对）；
- 但握手变成**纯粹的**超时重试，一次都没成功。

原因：`h1..h4` 是线缆上的类型号，**对端也得用同一套**。Cloudflare 边端只认标准的
1/2/3/4，我们改成大数后它直接丢包 —— 比原来更糟：本地不报错，对端不理你。

同一时刻引擎自己的 awg 拨号是成功的（`8.6.112.88:2408 握手成功，上游 ≈1332 KB/s`），
而引擎侧只设 `jc/jmin/jmax/i1`，其余全用 `amneziawg-go` 的默认值。

## 改法

渲染时**只传引擎验证过的四个键**：

```go
awg := map[string]any{"jc": b.Jc, "jmin": b.Jmin, "jmax": b.Jmax}
if i1 != "" { awg["i1"] = i1 }
```

`s1/s2/h1..h4` 一概不写，交给 mihomo 内置 `amneziawg-go` 的默认（就是标准类型号）。

测试 `TestAWGOptionOnlyEngineVerifiedKeys` 现在只允许这四个键，多一个就红。

## 另一个反复出现的问题（这次没修）

```
[engine] 连接失败: 系统 tun 已失效（bad file descriptor）
[vpn]    这次失败是本机 tun 收尾竞态（不是节点问题），等 400ms 用同一节点重试
```

一轮里出现 3 次，每次 3 秒左右白费。0.2.132 的重试只能救一次；根因是重建 tun
与 mihomo 仍持有旧 fd 之间的竞态，下一步单独处理。

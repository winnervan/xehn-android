# 0.2.175 发布说明

> 一句话：**宿主栈的 DNS 查询发往 `198.18.0.2:53`，而 dns-hijack 只配了
> `1.1.1.1` / `8.8.8.8`。** 没被 fake-ip 接住 → 当普通 UDP 进出口 → 解析全超时。

## 1. 上一版（0.2.174）真机结果：mixed-port 兜底三次全部命中

```text
[tunnel] 并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
[tunnel] OpenVPN 出口已开始转发（jp-183.76.241.248-1219，第 2 次探测，13s）
[tunnel] mixed-port 复核通过：中继 jp-183.76.241.248-1219 其实在转发（delay 接口误判）
[diag] 连接结束（成功=true） 耗时=42.0s
[vpn] 出口实测速度 ≈1.9 MB/s（JP家宽25）
[selfcheck] egress=1973KB/s tunnel=2190KB/s verdict=ok
```

**`egress=1973KB/s tunnel=2190KB/s verdict=ok`** —— 这是这套两跳链路跑出过的最好成绩，
而且隧道比出口还快。第二次也是同样的路径救回来的（`≈1.0 MB/s`）。

**结论：`/proxies/{name}/delay` 在这批出口上确实是误判源，mixed-port 才是准的。**

## 2. 这一版修的：DNS 查询压根没进 fake-ip

真机 0.2.174 抓到的原话（第一次看到 DNS 查询的**实际目的地**）：

```text
[tunnel] [mihomo] [UDP] 198.18.0.1:13836 --> 198.18.0.2:53 match Match using 订阅出口[openvpn-exit]
[tunnel] [mihomo] [UDP] 198.18.0.1:36274 --> 198.18.0.2:53 match Match using 订阅出口[openvpn-exit]
```

**宿主栈的 DNS 查询根本不是发往 `1.1.1.1` 或 `8.8.8.8`，而是 `198.18.0.2:53`**
（tun 是 `198.18.0.1/30`，`.2` 是网内另一个地址；部分 ROM 会把 tun 对端当默认 DNS）。

而 `dns-hijack` 只配了那两个公网地址：

```go
var hijackDNS = []string{"1.1.1.1", "8.8.8.8"}
```

于是这些查询**没被 fake-ip 中间件接住**，被当成普通 UDP 转发进出口，
出口又不放行 UDP:53 —— 这正是：

```text
[selfcheck] 隧道测速失败原因：… lookup cachefly.cachefly.net: i/o timeout
[acct] 前置专用账号不可用：… lookup api.cloudflareclient.com: no such host
```

**0.2.166 只修了「测速目标别用 fake-ip」，没修「DNS 查询有没有进 fake-ip 中间件」。**

### 改法

```go
const tunSelfDNS = "198.18.0.2"

func hijackAddrs() []string {
    out := make([]string, 0, len(hijackDNS)+1)
    for _, ip := range hijackDNS {
        out = append(out, ip+":53")
    }
    return append(out, tunSelfDNS+":53")
}
```

`tunSelfDNS` **只进 hijack 表、不进 `hijackDNS`** —— 它不是给应用用的 DNS，
只是「这条查询也得由内核自己回答」。

## 3. 新增硬门禁用例

`TestDNSHijackCoversTunSelfAddress` —— 钉住三件事：

1. `dns-hijack` 里必须有 `198.18.0.2:53`；
2. 原来两个公网地址不能丢（应用侧还在用）；
3. `198.18.0.2` 不许混进「下发给应用」的列表。

## 4. 验证方式

```text
[selfcheck] 隧道测速失败原因：（不再出现 lookup … i/o timeout）
[selfcheck] egress=… tunnel=… verdict=…
```

判定：

1. `[mihomo] [UDP] 198.18.0.1:xxxxx --> 198.18.0.2:53` 这行**应该消失**（被 hijack 接住了，
   内核自己回答，不再转发到出口）；
2. `lookup … i/o timeout` / `no such host` 应该跟着消失；
3. `tunnel=` 应能稳定出数字，`verdict` 才有意义。

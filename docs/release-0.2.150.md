# 0.2.150 · 「握手成功但数据不通」有一半是探针自己跳转跳死的

## 真机（2026-12-11 19:0x，0.2.149）

```
[warp]   warp-base failed to get the second response from http://1.1.1.1/:
         Head "http://1.1.1.1/": context deadline exceeded
[tunnel] OpenVPN 出口：中继 jp-… 预热通过（第 1 个候选先到）
[tunnel] OpenVPN 出口：中继 jp-… 握手成功但数据不通
         （cdn-cgi/trace: EOF；ip-api: HTTP 502；ipinfo.io: EOF），继续等其它候选
```

同一时刻 `/proxies/{name}/delay` 是通的（所以才会「预热通过」），可紧接着的三路
出口信息查询全挂。这三条不是同一个原因，**要分开修**。

## 原因一：`http://1.1.1.1/` 永远不会给你一个「终态」响应

在手机上直接实测（物理网络，不经隧道）：

```
$ curl -sSI http://1.1.1.1/                    → 301, Location: https://1.1.1.1/
$ curl -sS  http://1.1.1.1/cdn-cgi/trace       → 301（同一份 167 字节的跳转页）
$ curl -sS  http://1.1.1.1/generate_204        → 301
$ curl -sS "http://1.1.1.1/__down?bytes=1"     → 301
$ curl -sSI https://1.1.1.1/                   → 直连超时（墙内）
```

Cloudflare 在 80 端口对**任何路径**都回 301 → `https://1.1.1.1/`。探测端跟随跳转
后要再连 443：中继一旦不放行 443 到 1.1.1.1，第二跳就 `context deadline exceeded`
—— 而这跟「出口能不能转发字节」毫无关系。健康的中继因此被判死。

`expected=200-499` 救不了这一步：301 的确算「第一响应成功」，但后面的跳转仍然
由探测客户端自己完成。

## 原因二：数据面复核用的是三个**域名**

`confirmEgressDataPlane` 原来调 `FetchEgressInfo`：`www.cloudflare.com`、
`ip-api.com`、`ipinfo.io` —— 三个都要先解析域名。出口刚握完手那几秒 DNS 还没热，
解析本身就失败，于是「通」被写成「不通」（`EOF` / `HTTP 502` 都是拨号失败的形状）。

## 改法

1. **探针目标换成 HTTPS + 字面 IP，且轮换**（`egressProbeURLs`）：

   ```
   ① https://1.1.1.1/cdn-cgi/trace   ← 一次握手一个 200，没有第二跳
   ② https://1.1.1.1/
   ③ http://1.1.1.1/                ← 老目标留着，兜「80 通、443 不通」的链路
   ```

   两条预热路径（`waitWarpBaseReady` 的前置就绪、`warmupNativeViaAPI` 的出口探测）
   都改成按次轮换：单一目标被链路结构性掐死时，不会再整窗误判。
   前置那一环的单次预算 2s → 3s（多了一次 TLS 握手）。

2. **数据面复核改走字面 IP 的 trace**（新增 `subout.FetchTraceViaIP` /
   `ParseTrace`）：`https://1.1.1.1/cdn-cgi/trace`，全程不碰 DNS。域名那套只在
   它失败时兜底，且 6s → 8s。

3. **trace 的 `warp=` 当泄漏信号**：出口本该是中继，trace 却报 `warp=on`，
   就说明流量从**前置 WARP** 出去了（中继没在转发）。这比「出口 IP 与节点不一致」
   更早、更直接 —— 连接期直接判这条候选不算通，连上之后写进 `egressLeak` 熔断。

4. **出口信息两段式**：先 trace（IP + 属地，不依赖 DNS）立刻显示，再尽力用
   ip-api 补「家宽 / 机房 / 运营商」。以前两个源都要 DNS，DNS 一慢界面就一直停在
   「获取中…」。

## 这一版**没有**动的

- `系统 tun 已失效（bad file descriptor）` 的 rebuild race —— 还在。
- `warp-base` 反复 `Retrying handshake` 时的主动换端点 —— 还是被动等超时。
- 「握手成功但数据不通」里**真的**没转发的那部分候选：这一版只是把
  「被探针冤枉的」摘出去。真死的中继仍然会被正确否掉（trace 拿不到 200）。

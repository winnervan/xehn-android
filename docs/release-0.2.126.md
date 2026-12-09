# 0.2.126 · 自检说清「走的是哪种出口」

真机 0.2.125（09:2x，Psiphon 出口）：

```
[vpn] 本次连接：协议=awg，Psiphon 出口=true，OpenVPN 出口=false
[engine] 已连接，出口 172.235.214.180 (JP) · Akamai · AS63949 · 机房 · KIX
[selfcheck] ep=8.35.211.7:2408 proto=awg upstream=n/a tunnel=1657KB/s verdict=ok
```

`upstream=n/a` 有两个问题：

1. 这次根本没有「上游速度」可言 —— 出口是 Psiphon，不是 OpenVPN 节点；
2. Psiphon / 订阅出口不做出口测速（`measureExitBps` 只在 OpenVPN 路径调），
   所以 `egress=` 也是空的，读者只能看到 n/a。

现在按出口种类分三种措辞：

| 情况 | 日志 |
|---|---|
| 有出口且量到速度（OpenVPN 节点） | `egress=442KB/s tunnel=1657KB/s` |
| 有出口但没测速（Psiphon / 订阅） | `egress=psiphon(未测速) tunnel=1657KB/s` |
| 纯 WARP | `upstream=10361KB/s tunnel=1657KB/s` |

首页胶囊右侧同步：有出口速度写「出口 442 KB/s」，没测速写「Psiphon · 隧道 1.6 MB/s」，
纯 WARP 才写「上游 …」。

## 没做的事（记下来）

- **没有**给 Psiphon / 订阅出口加测速：那条链的「出口速度」其实就是隧道速度本身
  （没有第二跳节点），加一次测速只是多耗流量。要判断快慢，看 tunnel 就够。
- 上游基线在纯 WARP 下仍是 `n/a`：连接时扫描出的最佳端点速度还没接进快照。
  这是下一版的事（`[warp] 上游择优：本轮最快 …` 那一行的数字已经在日志里）。

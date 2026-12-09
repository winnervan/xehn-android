# 0.2.123 · 日志分级 + 有出口时显示出口基线

真机 0.2.122（08:00）日志：126 KB / 一次会话，其中可用行不到 60 条。

## 1. 日志分级（噪声从 608 行降到 0）

丢掉的是 mihomo 的逐连接流水：

```
[tunnel] [mihomo] [DNS] cache hit www.gstatic.com --> [113.108.239.162]
[tunnel] [mihomo] [Rule] use default rules
[tunnel] [mihomo] [TCP] 198.18.0.1:43710 --> 1.1.1.1:443 match Match using 订阅出口
[tunnel] [mihomo] [TCP] dial ... 14.116.242.250:8080 error: dial tcp ... context deadline exceeded
```

这些在「慢在哪一层」这个问题上没有信息量，却把 `[selfcheck]` / `[probe]` / `[vpn]`
挤到看不见，还触发限流（真机一秒丢 35 行）。现在每 200 行打一条汇总：

```
[log] 已省略 200 行 mihomo 明细（DNS/规则/超时连接）
```

**要看现场时**：`VpnLog.setMihomoVerbose(true)`（或 `filesDir/mihomo-verbose`）即全部保留。
崩溃、握手失败、状态机这些**不受影响**——只过滤上面那四类流水。

## 2. 有出口时显示出口基线

0.2.122 的日志是这样的：

```
[vpn] 出口实测速度 ≈284 KB/s（JP家宽01）
[selfcheck] ep=8.6.112.208:2408 proto=awg upstream=n/a tunnel=534KB/s verdict=egress_limited
```

`upstream=n/a` 是因为这个端点还没进速度池；而读者真正需要的是「出口 284 KB/s」。
现在有出口时改打：

```
[selfcheck] ep=... proto=awg egress=284KB/s tunnel=534KB/s verdict=egress_limited
```

首页胶囊右侧同理：`出口 284 KB/s · 隧道 534 KB/s`（没有出口时才写「上游 …」）。

## 3. 「出口 (JP)」不再带一个空 IP

```
- [engine] 已连接，出口  (JP)
+ [engine] 已连接，出口 IP 待补全（JP）
```

## 验收（装机后一次连接应能看到）

- 日志总量从 126 KB 降到 ~20 KB；
- `[selfcheck]` 行里出现 `egress=`，且与 `[vpn] 出口实测速度` 对得上；
- 首页胶囊右侧显示 `出口 X · 隧道 Y`。

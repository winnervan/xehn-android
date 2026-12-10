# 0.2.135 · 出口回退熔断：出去的不是那个家宽，就断开

## 真机证据（2026-12-11 06:2x，0.2.133）

```
[vpn] 本次第 1/3 个：JP家宽17（160.86.192.75:1195 …）
[tunnel] [mihomo] [OpenVPN](openvpn-exit~1) handshake complete:
         prefixes=[10.211.1.89/32] routes=[] peer-id=16777215 …
[vpn] 出口实测速度 ≈6.6 MB/s（JP家宽17）        ← 家宽不该有 6.6 MB/s
[engine] 出口 IP 已补全：116.18.91.65 (CN) · Chinanet GD · AS4134 · 家宽
```

节点在日本，出口却是**中国电信广东**。mihomo 说握手完成，实际出去的地址不是那个
家宽 —— 流量回退到了 WARP 或直连。

在「要家宽 IP 躲风控」这个用途里，这比慢严重得多：顶着「JP家宽17」的名字，实际用
中国电信的 IP 去登录、下单，用户完全不知情。

## 改法：校验 + 熔断

1. **校验**（引擎）：`markNativeEgressReady` 从节点 id 里取期望 IP
   （`jp-118.240.250.95-1343` → `118.240.250.95`），查回出口信息后比对，
   不一致就写 `subEgressLeak`；
2. **上报**：`Engine.StatusJSON` 增加 `egressLeak` 字段（空 = 正常）；
3. **熔断**（界面）：连上后读到非空 `egressLeak` → 记警告 + `teardownAfterFailure`
   ——**直接断开**，不留「提示后继续」。

这是 WarpExit 那套里唯一的真正有价值的设计点（它叫 kill-switch），也是我之前说
「要抄的」那两条之一。

## 边界

- 只对 **OpenVPN 原生出口**生效（`subEgressLeak` 在 `markNativeEgressReady` 里写）；
  Psiphon / 订阅出口没有「节点 IP」可对，不误判；
- 取不出节点 IP（id 格式异常）时跳过校验，不拿错 IP 去比对；
- 换中继会清空标记（`markNativeEgressReady` 开头），不会把上一轮的结论带到新中继。

## 还没做

回退的**根因**仍未定位：为什么 mihomo 的 openvpn 出站 handshake 完成却把数据送去了
别处。本版只保证「一旦发生就不会让用户蒙在鼓里」。下一步要抓 `openvpn-exit` 的
数据面字节计数与 `/connections` 链路，而不是继续换节点。

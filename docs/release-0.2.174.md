# 0.2.174 发布说明

> 一句话：**OpenVPN 正在发 keepalive，而三条 delay 探测全超时 —— 坏的可能不是中继，
> 是 delay 这个接口测不出这条链路。** 全灭之后用 mixed-port 再验一次。

## 1. 上一版（0.2.173）真机结果：新机制按设计触发

```text
[tunnel] 全部 3 个候选都在 10m0s 内失败过（连续第 1 轮）：不丢候选，短窗 8s 再试
[tunnel] 全部 3 个候选都在 10m0s 内失败过（连续第 2 轮）：不丢候选，短窗 8s 再试
[tunnel] 连续 3 轮候选全灭：清空失败记忆，本轮按满窗 20s 重试（短窗一直不够用）
```

✅ 短窗→满窗的升级路径完全按设计走。但**满窗也全灭**。

## 2. 这一轮最重要的发现：两组互相矛盾的事实

同一份日志、同一轮里：

```text
[tunnel] [mihomo] [OpenVPN](openvpn-exit~1) handshake complete: prefixes=[10.211.1.241/32]
[tunnel] [mihomo] [OpenVPN](openvpn-exit~1) sent ping packet after 10s idle      ← 链路活着
[tunnel] OpenVPN 出口：中继 jp-183.76.241.248-1219 未能起来（20s 内… Timeout → http://208.67.222.222/）
[tunnel] OpenVPN 出口：中继 jp-138.64.213.195-56621 未能起来（20s 内… Timeout → https://8.8.8.8/）
[tunnel] OpenVPN 出口：中继 jp-1.21.53.5-5144      未能起来（20s 内… Timeout → https://8.8.8.8/）
```

**OpenVPN 层握手成功、在发 keepalive（`sent ping packet`），而三条
`/proxies/{name}/delay` 探测全超时。**

也就是说：坏的可能不是中继，而是 **delay 这个接口在这条链路上就是测不出来**。

顺带这一轮还出现了第一次 `AUTH_FAILED`：

```text
[mihomo] [TCP] dial 订阅出口 (…) … error: make OpenVPN handshake: openvpn authentication failed: AUTH_FAILED
```

明确了「节点真的拒绝」这一种额外死法，只是它和 Timeout 混在一起，暂时无法定位到具体是哪个出口。

## 3. 改法：全灭之后用 mixed-port 再验一次

两条路本来就不同：

| 探测 | 走的路 |
|---|---|
| `/proxies/{name}/delay` | 内核**按出口名**拨一次，不经过出口组 |
| mixed-port | **完整用户路径**：mixed-port → 出口组 → openvpn 出站 → 前置 → 中继 |

前者坏了不代表后者坏。所以并行预热全灭时，花最多一个候选的窗口去试后者：

```go
if mixedPort > 0 && len(cands.NodeIDs) > 0 {
    report("并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）")
    // 切组到首选 → warmupNativeViaMixedPort → confirmEgressDataPlane
    // 通过就 markNativeEgressReady 直接返回成功
}
```

日志会变成：

```text
并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
mixed-port 复核通过：中继 jp-183.76.241.248-1219 其实在转发（delay 接口误判）
```

**代价**：全灭轮最多多花一个预热窗口（20s）。**收益**：命中一次就省掉用户整轮重来。

## 4. 新增硬门禁用例

`TestMixedPortFallbackAfterWipeout` —— 结构性合同，钉住三件事：

1. 全灭分支里必须有 mixed-port 复核调用（`delay` 一坏就是整轮失败）；
2. 复核通过后必须再走 `confirmEgressDataPlane`（0.2.136 的教训：预热通过 ≠ 在转发）；
3. 复核通过后必须 `markNativeEgressReady`（否则出口信息不记录）。

## 5. 没动的东西

- 短窗/满窗三轮升级（0.2.173）
- 前置抖动改判换端点（0.2.169）、前置重握手摘端点（0.2.167）
- 探针目标多 ASN（0.2.168/170/172）、fake-ip 拒绝表（0.2.166）
- MTU 链（已复核：`1192 + 41 + 28 = 1261 ≤ 1280`，不动）

## 6. 验证方式

```text
并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
```

判定：

1. 出现 `mixed-port 复核通过` → 确认 delay 接口是误判源，这条链路本来能用；
2. **没有**出现这一行、且仍全灭 → 这次不是 delay 的锅，中继真的不通；
3. 两种情况下失败轮耗时都不该超过原窗口 + 20s。

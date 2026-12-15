# 0.2.197 —— 测速归属：别信可能过期的状态快照

一个主题：出口测速**记给谁**。不改选点、不改窗口、不动链路。

## 先确认上一版的结果

**账号重置 0 次。** 0.2.195 那个「一个字的排除词」修对了：这份日志里
`连续 N 次连接失败，已重置本地 WARP 账号` 一次都没出现，尽管本轮同样有过
`试了 3 个 OpenVPN 中继都没能开始转发`。

## 真机证据（0.2.196，2026-12-15 07:0x）

App 侧本来就有「用出口 IP 反查节点」的逻辑：

```kotlin
// 连上了，但**是哪个节点通的**要认准：引擎没把节点 id 报给上层
// （那是 aar 的接口，改它要重打 gomobile），所以用出口 IP 反查
val exitIp = EngineBridge.state.value.exitIp
val node = nodes.firstOrNull { it.ip == exitIp } ?: first      // ← 兜底是「点选的那台」
```

问题在 `?: first`：**状态快照还没刷新时，它会静默把读数记给点选的节点。**

这一轮能证实的一次：

```
[vpn]    本次第 1/3 个，候选共 24 个：JP家宽18（Japan 133.32.130.81:9609 …）
[tunnel] 中继 jp-133.32.1.84-1565 预热通过（第 2 个候选先到）   ← 备选中继赢了
[engine] 出口 IP 已补全：133.32.1.84 (JP) · ARTERIA Networks
[engine] 出口测速（经 mixed-port 127.0.0.1:39969）≈153 KB/s
[vpn]    出口实测速度 ≈153 KB/s（JP家宽18）
```

随后下一轮的候选行给出了归属证据 —— 153 KB/s 被记在 `133.32.130.81` 上，
而它一次都没转发过：

```
[vpn] 本次第 1/3 个…… JP家宽01（133.32.130.81:9609 …，实测 ≈153 KB/s）
```

真正在转发的是 `jp-133.32.1.84-1565`（出口 IP `133.32.1.84`），它那一轮仍是
「实测 未测」。

**其余两轮不作数**：第三轮的标签本来就对（`JP家宽18` 当时确实指 `133.32.1.84:1565`），
第二轮的 95 KB/s 归属无法从日志判定。所以准确说法是「至少有一次记错，
且机制允许它静默记错」，不是「轮轮都错」。

## 为什么「出口 IP 反查」这条路本身也不可靠

同一份日志里最快的那一轮（≈3067 KB/s），三个出口信息查询**全失败**：

```
[engine] 出口附加信息查询失败（不影响连接）：cdn-cgi/trace: Get "…": EOF；
         ip-api: HTTP 502；ipinfo.io: Get "…": EOF
[engine] 出口测速（经 mixed-port 127.0.0.1:42931）≈3067 KB/s
```

那一轮 `exitIp` 是空的，只能靠 `?: first`。碰巧首选赢了（`第 1 个候选先到`）
所以没记错，但这是运气。

## 改法：引擎直接回权威字段

`warpBackend.subExitNodeID` 本来就是「**数据面确认转发之后**」才写的
（`markNativeEgressReady`，紧跟 `confirmEgressDataPlane` 通过），写入的是
**预热赢家的节点 ID**（`markNativeEgressReady(r.node)`）。它不依赖任何网络查询，
也不需要对快照做时序猜测。

- `engine/session.go`：新增 `ExitRelayNodeID` → JSON `exitRelayNodeId`（omitempty）
- `engine/warpbackend.go`：`exitRelayNodeID()` 带锁读口；非 `openvpn` 出口一律返回空
  （Psiphon / 订阅 / 纯 WARP 没有 `openvpn-exit` 组，报出来会让 App 记到毫不相干的节点）
- `engine/engine.go`：`StatusJSON` 里与 `EgressLeak` 同一处填

App 侧归属顺序：

1. `exitRelayNodeId` —— 权威，命中就用它
2. 出口 IP 反查 —— 兜底（老引擎 / 字段为空时），同 IP 多端口优先「点选的那台本身」
3. 都没有 → **不记**，并在日志里说明「确认不了实际中继」

第 3 条是关键：以前这种情况会静默记给点选的节点。**宁可不记，也不记错** ——
记错的数字会活 6 小时并参与排序，把错误带进下一轮选点。

## 顺带：日志里的 `JP家宽18` 不是身份

`OpenVpnNodePicker.slotLabel` 的编号是「当前排序里数出来的」（`cc + 类别 + 下标`），
排序一变编号就换 —— 同一份日志里 `JP家宽18` 早些时候是 `133.32.130.81:9609`，
后来又变成 `133.32.1.84:1565`。读者无法对上号（我自己第一遍就读错了）。

日志行现在带上**稳定身份**：

```
[vpn] 出口实测速度 ≈153 KB/s（JP家宽18 · 133.32.1.84:1565）：备选中继跑赢了预热，
      读数记给它，不记给点选的 JP家宽18
```

界面里的编号语义不动（那是「设置页列表里的第几个」，产品决定）。

## 测试

| 用例 | 钉住什么 |
|---|---|
| `TestSnapshotExitRelayNodeIDJSON` | JSON 名是 `exitRelayNodeId`；空值走 omitempty 不出现（Kotlin 用 `optString(…, "")`，两种形态都要安全） |
| `TestExitRelayNodeIDOnlyForOpenVPN` | 只有 `subEgressKind == "openvpn"` 才返回值；Psiphon / 未设置一律空 —— 否则 App 会把读数记到毫不相干的节点上 |

Kotlin 侧（`EngineBridge.kt` / `WarpVpnService.kt`）由 CI 的 `assembleDebug` 编译验证。
本项目没有 Kotlin 单测基础设施，所以判据已尽量压在 Go 侧。

## 这一版没做

- **`slotLabel` 本身不稳定**：改它要动设置页列表的编号语义，是产品决定。
- **`val node = nodes.firstOrNull { it.ip == exitIp } ?: first`（1379 行）这个兜底仍在**：
  它还影响出口校验/泄漏判定用的 `node`，改动面比测速归属大。测速这边已经不吃它了。
- **一次成功、三次失败**：失败形态都是「前置健康 + 中继没能开始转发」，指向候选池质量。
  这份日志里 `133.32.130.81:9609` 自报 227465 KB/s、实测 153 KB/s —— 自报值毫无参考价值，
  但也不能据此判定「节点不行」，需要更多样本。

---

## 0.2.198：补登记（0.2.197 的自检没有覆盖到本版改动）

0.2.197 发布时 CI 是 **119 PASS / 0 FAIL**，与 0.2.196 完全相同 ——
`TestSnapshotExitRelayNodeIDJSON`、`TestExitRelayNodeIDOnlyForOpenVPN`
一条都没跑。

原因：这一轮为了绕开 artifact 故障，把 `ci.yml` **回退到 0.2.196 的定义**，
而那两个用例的 `-run` 登记是回退之后才加的，于是被一起丢掉了。
同一个坑在 0.2.195→0.2.196 刚刚踩过一次（登记到了错误的包）。

0.2.198 只改 `ci.yml` 一行 + 版本号，让自检真正覆盖测速归属的改动。
预期计数：119 → **121**。

**检查清单更新**：加用例时要同时确认
1. 测试文件属于哪个包（`engine/*.go` → `.`，`engine/warp/*.go` → `./warp`，
   `engine/subout/*.go` → `./subout`）；
2. **回退 `ci.yml` 之后要重新登记** —— 回退会静默带走这些行；
3. 自检计数有没有 +1（计数不变就是没跑）。

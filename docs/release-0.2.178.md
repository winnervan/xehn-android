# 0.2.178 发布说明

> 一句话：**我们把「内核刚起来几十毫秒」当成了「前置好不好」的证据。**
> 0.2.177 的四次尝试，四次都是同一个形状，最后三次全灭。

---

## 1. 0.2.177 真机结果

### ① 修好的部分确实修好了

- `[selfcheck] DNS 自诊跳过：1.1.1.1:443（字面 IP，不吃 DNS）此刻都不通…` —— 0.2.177 的前置问句生效，
  **没有再出现「断线后判 hijack 没接住」那种假结论**。
- 没有出现过一次 `connect: connection refused` 的心跳（0.2.177 的端口跟随生效）。

### ② 但这一轮整体是失败的：3 个节点 × 各 3 次中继，全部没连上

```text
[engine] 连接失败: 试了 1 个 OpenVPN 中继都没能开始转发（最后一个错误：出口在 20s 内没能开始转发: Timeout → https://8.8.8.8/）
… 耗时=64.2s
[engine] 连接失败: 前置交接后数据面不通：第 1 次探测超时，内核已自报前置重握手 2 次（会话已断，不再等剩余 2 次）：Timeout
… 耗时=64.7s / 34.0s
[engine] 本次已试 3 个节点都没成功，先停在这里
```

### ③ 四次尝试，四次都是同一个开头

```text
[tunnel] WARP 前置移交内核 wireguard 出站（8.6.112.39:2408，MTU 1280…）
[tunnel] [mihomo] [WG](warp-base) UDP bind has been updated
[tunnel] [mihomo] [WG](warp-base) Interface state was Down, requested Up, now Up
[tunnel] 前置交接后数据面未通（第 1/3 次）：Timeout          ← 内核起来后几十毫秒
[tunnel] [front] 前置心跳 1 失败：Timeout（连续 1 次，内核自报重握手 0 次）
[tunnel] 前置 8.6.112.39:2408 本轮不成立（第 1/2 次）：换端点重来
```

紧接着的下一行才是内核自己的 `Received handshake response` —— 也就是说我们问的时候，
**内核里那条 wireguard 还没握上手**。这一问测的是「内核起没起来」，不是「前置好不好」。

`waitWarpBaseReady`（0.2.150 就写好的那个就绪等待）一直排在交接探测**之后**，
所以它从来没帮上这个忙。

### ④ 另一个好消息（这一版不动）

```text
[tunnel] [warp] 8.6.112.123:2408 复测 ≈1415 KB/s（首次 ≈167 KB/s）
```

上游复测救回了一个候选（167 → 1415 KB/s）。

---

## 2. 这一版改什么：交接探测前先等前置就绪

`probeWarpBaseDataPlane` 增加一个 `waitReady func()` 参数，**探测之前先调它**；
调用点接上早就存在的 `b.waitWarpBaseReady(ctx, apiPort, report)`（最多 10 秒、
每 500ms 探一次 warp-base 能不能过字节）。

```go
if perr := probeWarpBaseDataPlane(apiPort, fw, func() {
    b.waitWarpBaseReady(ctx, apiPort, report)
}, report); perr != nil { … }
```

于是顺序变成：**内核起来 → 等它真的能过字节（通常 1–3 秒）→ 再问「前置好不好」→
才轮到 0.2.163 的早判**。判据一个字没改，改的是「什么时候才有资格问」。

订阅模式那条路没有这个等待（内核是另一套起法），传 `nil` 保持原行为。

---

## 3. 新增硬门禁用例（已同步 `ci.yml`）

| 用例 | 守什么 |
|---|---|
| `TestFrontProbeWaitsForReadyFirst` | 就绪等待必须发生在探测之前，且只调一次；探不到控制器时仍要报 `errWarpBaseNoDataPlane` |
| `TestFrontProbeReadyWaitIsOptional` | `nil` 安全：订阅模式那条路不能 panic，结论也不能变 |
| `TestFrontProbeReadyWaitKeepsVerdictWording` | 措辞与 `errors.Is` 链路不许被顺手改掉（上层靠它决定换端点还是换节点） |

---

## 4. 没动的东西

- 0.2.163 的早判（`frontProbeVerdictOf`）与 0.2.177 的三态
- 0.2.169 的 laggy 判据、0.2.174 的 mixed-port 复核、0.2.165 的出口切换
- `dns-hijack` / fake-ip（0.2.176 已证生效）
- MTU 链、`minSdk = 23`

---

## 5. 验证方式

下一份日志里，每个新内核起来之后应该是这个顺序：

```text
[tunnel] [mihomo] [WG](warp-base) Interface state was … now Up
[tunnel] [warp] 前置就绪（warp-base 可过数据，1s）        ← 新增的就绪等待
[tunnel] 前置交接后数据面已通：17x ms（第 1/3 次）
```

不该再出现「`Interface state … now Up` 紧跟着 `前置交接后数据面未通（第 1/3 次）：Timeout`
＋ `前置心跳 1 失败` ＋ `本轮不成立：换端点重来`」这套连招。

排队下一版：`HTTP 429` 测速限流 → `forward_slow`（本机转发段）→ 前置重握手 N 次（0.2.167 只摘端点没治根）。

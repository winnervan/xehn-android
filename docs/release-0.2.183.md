# 0.2.183 发布说明

> 一句话：**0.2.182 的判据全中（自检不再在刚连上那两秒判死；0.2.174 的复核这次真的
> 救回一次）。这一版只做一件事：别在不可能有结果的等待上烧时间。**

---

## 1. 0.2.182 判据：全中

```text
[diag]   连接结束（成功=true） … 耗时=13.5s
[vpn] 出口实测速度 ≈2.3 MB/s（JP家宽16）
[selfcheck] DNS 自诊 查询 speed.cloudflare.com：… 宿主栈→198.19.0.7
[selfcheck] ep=8.6.112.81:2408 proto=awg egress=2374KB/s tunnel=3060KB/s verdict=ok
```

- `[selfcheck]` 不再紧跟 `连接结束`，`verdict=tunnel_unreachable` 的假阴性消失；
- 全灭且无握手的轮次仍是 27.5s / 27.2s（0.2.181 的收益保留）；
- **0.2.174 的复核这次真的救回一次**：

```text
[tunnel] 并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
[tunnel] OpenVPN 出口已开始转发（jp-131.147.221.99-1195，第 3 次探测，16s）
[tunnel] mixed-port 复核通过：中继 jp-131.147.221.99-1195 其实在转发（delay 接口误判）
[diag]   连接结束（成功=true） … 耗时=45.6s
```

那一轮里 `[OpenVPN](openvpn-exit~1) sent ping packet` 一直在打 —— 门判（0.2.181）
据此放行，判断正确。

## 2. 这一版改什么

### ① 只有 1 个候选时，窗口 20s → 12s

```text
[tunnel] WARP 模式：OpenVPN 出口候选 1 个（首选 kr-125.141.9.212-50366 + 0 个备选中继）
[tunnel] OpenVPN 出口：中继 kr-125.141.9.212-50366 未能起来（出口在 20s 内没能开始转发: Timeout）
[diag]   连接结束（成功=false） … 耗时=27.2s
```

20s 窗口是为「并行、谁先到用谁」服务的。只有 1 个候选时不存在「先到」，
等满 20s 只等于把失败轮拖长 8 秒。新增纯函数：

```go
func nativeWarmupWindowFor(candidates int) time.Duration  // ≥2 → 20s；≤1 → 12s
```

12s 的依据：真机里**成功的**首拨握手都在 10s 内完成。

### ② 凭据被拒不再等窗口

```text
[tunnel] [mihomo] [TCP] dial 订阅出口 … error: make OpenVPN handshake:
         openvpn authentication failed: AUTH_FAILED
```

超时是「还没答」，`AUTH_FAILED` 是「答了，拒绝你」。新增 `openvpnAuthFailed(msg)`，
在 `warmupNativeViaAPI` 里命中就立刻返回：

```text
OpenVPN 出口：<节点> 拒绝登录（AUTH_FAILED），立刻放弃这个候选
```

每份真机日志都能见到 1–3 次这条错误（0.2.179/0.2.180/0.2.181/0.2.182 都有），
而它出现时我们还在窗口里一轮轮重试 —— 同一个答案问八遍。

## 3. 硬门禁（CI 显式 `-run`，新增两个）

| 用例 | 守什么 |
|---|---|
| `TestNativeWarmupWindowFor` | 0/1 个候选走短窗、≥2 个走满窗、短窗必须小于满窗 |
| `TestOpenVPNAuthFailedDetector` | `AUTH_FAILED` / `authentication failed` 认得出；`Timeout` / `Read timed out` 不许被误认 |

## 4. 下一份日志要看的三行

1. 单候选轮次的总耗时：27.2s → 应降到 ≈19s；
2. 出现 `拒绝登录（AUTH_FAILED），立刻放弃这个候选` 时，该轮不应再为同一个候选
   刷「握手中…（第 N 次）」；
3. 多候选轮次（≥2）窗口不变，仍是 20s。

## 5. 还没解决的（按优先级）

1. **连通时间仍有水分**：本轮 27.5 + 27.2 + 13.5 = 68s 才连上（三次换节点），
   好的时候 13.5s。下一步要看「为什么三个 JP 家宽候选会同时全灭」——
   本份日志里 `8.6.112.81` 上游 5–9 MB/s，前置完全健康，所以是中继侧；
2. **`AUTH_FAILED` 的根因**：同源并发登录（本例是 3 条并行 + 混合复核）；
3. **前置专用账号注册超时**：本轮出现一次
   `POST /reg: context deadline exceeded`，回落主账号后连接正常；
4. APK 94MB 瘦身；家宽白名单持久化；MASQUE 兜底。

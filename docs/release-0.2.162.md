# 0.2.162 发布说明

> 一句话：**失败轮不再重放上一轮的死中继。** 记过的中继垫到候选末尾，并且只给
> 8 秒自证窗口，而不是清空记忆后按原顺序再烧 20 秒。

## 1. 这一版只改一件事

0.2.160 的真机失败轮耗时对不上硬指标（目标 ≤27s）：

| 轮次 | 实测 |
|---|---|
| 3 中继全失败 | 31.6s |
| 2 中继全失败 | 38.4s |

而那批候选，**正是上一轮刚烧满窗口、已经写进失败记忆的同一批**。旧代码在
「全部候选都在 TTL 内失败过」时会整体清空失败记忆再原样重试，等于把同样的
死法按同样顺序重放一遍 —— 用户白等 30 秒，什么都没学到。

## 2. 改了什么

### 2.1 `freshOpenVPNIDs`：垫后，不再清空记忆

`engine/warpbackend.go`

| | 0.2.161 及之前 | 0.2.162 |
|---|---|---|
| 部分失败过 | 直接剔除，候选数变少 | 垫到末尾，**一个都不删** |
| 全部失败过 | 清空记忆 + 原样返回 | 保持旧顺序，但**标注窗口缩短** |
| 记忆的作用 | 剔除 | 排序 + 窗口 |

保留候选是底线：用户可能刚切到一个整体抖动/整体不可用的国家，删掉候选就会让
「再点一次连接」变成永远没有东西可试。

### 2.2 新常量 `nativeOpenVPNWarmupWindowDead = 8s`

`engine/egress_native_openvpn_connect.go`

- 健康/未知候选：仍给满窗 `20s`。
- TTL 内失败过的候选：只给 `8s`。

8s 的下限依据来自**成功轮**实测：开始连接到「中继预热通过」最快 6.5s，中继
自己那一段通常 <10s。8s 足够任何一条健康中继在最顺的情况下自证；给不够就说明
它本来也要靠运气。

### 2.3 窗口变成可变量，一路传到底

`warmupNativeOpenVPN` → `warmupNativeOpenVPNWindow(ctx, …, window)`，
`warmupNativeViaAPI` / `warmupNativeViaMixedPort` / `warmupNativeOpenVPNQuiet`
全部接受显式窗口。并行预热里每个候选**各问一次**
`openVPNRecentlyFailed(nodeID)`，各自拿满窗或短窗。

同时补了一条容易漏的钳制：**单次探测预算不得超过窗口剩余**。没有它短窗就是摆设
—— 窗口 8s 而第一次探测给 15s，实际会等 15s 才回到循环条件，省下来的 12 秒
又吃回去了。mixed-port 兜底路径的 `http.Client.Timeout` 同样压在窗口内。

预期效果：列表整体不健康时，失败轮从 ≈31s 压到 ≈12s；只要有一个健康候选，
它照旧享受满窗。

## 3. 新增硬门禁用例（已同步 `ci.yml`）

`engine/egress_failmemory_test.go`

| 用例 | 守什么 |
|---|---|
| `TestFreshOpenVPNIDsKeepsCandidates` | 候选数不许变；失败过的必须垫后；记忆不许清空 |
| `TestFreshOpenVPNIDsAllFailedKeepsOrder` | 全失败时保旧顺序、保候选、保记忆，报告写明窗口缩短 |
| `TestOpenVPNRecentlyFailedWindow` | 短窗只给 TTL 内真失败过的；过期/没见过给满窗；短窗必须真短 |

CI 的 `go test -run '<pattern>'` 是显式的，已把
`TestFreshOpenVPNIDs|TestOpenVPNRecentlyFailedWindow` 加进 `engine` job 的模式串。

## 4. 没动的东西（避免误伤）

- 预热窗口满窗值仍是 **20s**（0.2.160 的结论，不要回退到 32s）。
- `markOpenVPNFailed` 的 10 分钟 TTL 不变。
- MTU 链、三出口预渲染、换出口只 `PUT /proxies/订阅出口` 的规矩全部不变。
- `[出口]` 免限流白名单是 0.2.161 的事，本版沿用。

## 5. 验证方式

真机跑一轮，盯这几行：

```text
全部 3 个候选都在 10m0s 内失败过：不丢候选，按旧顺序试但预热窗口缩到 8s
N 个最近失败过的节点垫到最后（10m0s 内不优先试，窗口 8s）
OpenVPN 出口：中继 XXX 未能起来（出口在 8s 内没能开始转发: …）
```

判定：

1. 失败轮总耗时应落在 **12s 上下**（不再是 31/38s）；
2. 出现「垫到最后」说明记忆在起作用，且没有候选被删；
3. 若仍有健康候选，应看到它满窗通过并正常连上。

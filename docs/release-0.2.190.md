# 0.2.190 发布说明（收尾版）

> 一句话：**家宽标记不许被下一轮的证据降级。** 这是必读 §8 挂了很久的老账，
> 也是唯一一条和「出口必须是家宽」这个硬性取舍直接相关的未了项。

---

## 1. 这一版改什么

`warp/vpngate_sources.go`：节点列表合并时，原有的复用规则只挡「新值未知」：

```go
if (cur.Class == "" || cur.Class == "unknown") && old.Class != "" && old.Class != "unknown" && old.ClassSource != "heur" {
```

于是同一台机器这一轮被某个数据源判成**机房**，家宽标记就永久丢了。新增：

```go
func classDowngradeBlocked(oldClass, oldSource, newClass string) bool
// 旧值是 residential（且非启发式）→ 新值是 datacenter / 空 / unknown 时拦住
```

升级（未知→家宽、机房→家宽）与平级一律放行；启发式判出的家宽本来就不作数，
不享受保护。

## 2. 硬门禁

| 用例 | 守什么 |
|---|---|
| `TestClassDowngradeBlocked` | 家宽被降级成机房/未知要拦住；启发式家宽不保护；升级/平级放行 |

## 3. 关于 APK 瘦身（没做，说明原因）

`app/build.gradle.kts` 里 `abiFilters` 已经只有 `arm64-v8a`、`minifyEnabled` 与
`shrinkResources` 都已开。剩下的 94MB 主要是两块**原生库**：Psiphon 的 tunnel-core
和 mihomo。砍任何一块都不是「瘦身」，是功能取舍（去掉 Psiphon 出口 / 去掉内核），
不该放在收尾版里赌。

## 4. 这一轮（0.2.161 → 0.2.190）交付了什么

| 类别 | 内容 |
|---|---|
| 判据 | 空闲重握手、应答销账、换端点清零、delay 报错算探测废、无握手跳复核、单候选不换端点、端点试检摊短、低样本重测、前置判死触发重连、家宽不降级 |
| 链路 | WARP 前置 + OpenVPN 家宽出口；连接 11–18s 常见，最差 52s 靠换端点救回；速度 0.6–2.9 MB/s，多次 verdict=ok |
| 备选 | UDP 全灭后优先试 TCP 中继（0.2.189） |

## 5. 遗留（写进必读 §12，不再按版推进）

1. `forward_slow`：本机转发段（gVisor + 双跳），历史上测到过 5311KB/s，是抽样波动不是墙；
2. 旧内核关闭后残留 keepalive（`operation not permitted`）—— 上游 goroutine 泄漏，只费电；
3. filter 层：`AUTH_FAILED` 只做诊断，不进失败记忆（分不清是哪条出口）；
4. MASQUE 兜底（pin 过期、h3 sendmsg 不可用）。

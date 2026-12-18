# 0.2.222 — 出口和隧道都慢时，不许判「本机转发慢」

## 真机（0.2.221）的误判

```
[engine] 出口测速（经 mixed-port 127.0.0.1:xxxxx）≈634 KB/s
[selfcheck] ep=… proto=… egress=634KB/s tunnel=172KB/s
            verdict=forward_slow
            hint=出口节点自测够快而隧道慢：瓶颈在本机转发段，换节点无效
```

634 KB/s 的出口 **并不够快**（地板是 1 MB/s = 1024 KB/s），可 `selfcheckVerdict`
的 `egressBps > 0` 分支只有三格：`ok` / `egress_limited`（隧道 ≥ 出口的 2/3）/
`default → forward_slow`。两个都低时既不是 `ok`，比例也够不上 `egress_limited`，
于是落进 `default`，把「两个都慢」写成了「出口够快、本机转发慢」。

对用户的后果很直接：这条 hint 会让人去查 tun / 转发链路，而实际可能只是
节点在这一分钟抖了一下 —— 换节点或等一轮就有用，但按 hint 做全是白工。

## 判据改动（`engine/selfcheck.go`）

`egressBps > 0` 分支现在是四格，顺序不能换：

| 条件 | 结论 |
|---|---|
| `tunnelBps >= 地板` | `ok` |
| `tunnelBps*3 >= egressBps*2` | `egress_limited`（出口是瓶颈） |
| `egressBps < 地板` | **`both_low`**（新） |
| 其余（出口 ≥ 地板 且 隧道 < 出口 2/3） | `forward_slow` |

要点：

- `forward_slow` 现在**必须** `egressBps >= selfcheckGoodBps`：出口自己都没过地板，
  就没有资格说「出口够快」；
- `both_low` 的 hint 固定为
  「出口和隧道都低，分不清是节点波动还是转发，先同口径复测」——
  不指认任何一台机器，也**不会**出现「出口自测够快」这半句；
- 比例判断仍然在 `both_low` **之前**：真机 263/249 KB/s 这一格（出口自测 263、
  隧道 249，比例为出口的 94%）必须继续判 `egress_limited`，不能被新分支吃掉；
- `tunnelBps <= 0` 那两条（`tunnel_unreachable`，有/无出口基线）一个字没动。

## 测速口径对齐（`engine/warp`）

以前两侧窗口不一样，判据却在比这两个数：

| 测量 | 预热 | 采样 |
|---|---|---|
| 出口（`MeasureViaLocalSocks`） | 800ms | 2s |
| 隧道（`systemTunnelBpsVia`） | 600ms | 1.2s |

0.2.222 起新增 `warp.SelfcheckProbeWindows()`，两条路都只读它：

- `socks_speed.go` 的 `MeasureViaLocalSocks`（通用版，不带 Tuned）；
- `diag_system.go` 的 `systemTunnelBpsVia`。

常量仍是一处，谁调窗口两侧一起变；`TestSelfcheckProbeWindowsAligned` 把
(800ms, 2s) 钉住。隧道各目标的预算随之从 12s/8s 调成 13s/10s ——
新窗口比旧的多 1.6s，旧预算会把「采样刚结束」误杀成「测速被取消」。

## 背靠背复测 + 时间差

`runSelfcheck` 在隧道刚量完、且隧道低于地板、且这条会话有出口时，**紧接着**
再量一次出口（同样的 800ms + 2s，中间不睡），用它替换 App 回传的基线：

- 成功 → 判据用的是同一时刻、同一口径的两个数；
- 失败 → 回退到 App 回传的 `EgressBps`，并把**时间差**写进日志：

```
[selfcheck] 出口复测：经 mixed-port 127.0.0.1:xxxxx 没拿到数据（…）；
            改用 App 回传基线 634KB/s（实测于 23s 前，与隧道测速不同窗口）
```

时间差来自 `session.egressAt`（`setEgressBps` 写入、`setExit` 清零、写 0 不刷新）。
它**不进 Snapshot**：界面用不到，也不动给 Kotlin 的 JSON 契约。

## MTU 核对（没有改任何值）

- 系统 tun `1160`：**有意为之**，不是写错。Kotlin `WarpVpnService.kt` 的
  `OPENVPN_TUN_MTU` 与 Go 侧 `warp.openVPNTunMTU` 同值，推导写在两处注释里 ——
  外层 netstack MTU 1280 / MSS 1240，内层再套 OpenVPN 头（长度 2 + opcode 1 +
  HMAC 20 + IV 16 + CBC 填充 ≤16 ≈ 55），内层最多约 1185；按 1280 会把一个包拆成
  1240+160 两段，1160 让它正好落进一个外层段。守护用例
  `warp.TestOpenVPNTunFromPush`（`tun.MTU == 1160`）。
- mihomo Tun `1192`：属于**另一层**（native OpenVPN 出口 / 订阅 tun 入站），
  算法是「前置 MTU − 88 字节封装预算，再按 8 字节取整」，1280−88=1192，见
  `engine/egress_native_openvpn.go` 的 `nativeOpenVPNMTUFor` 与
  `engine/egress_native_mtu_test.go` 的 `TestOpenVPNMTUDefaults`（前置 1280 → 1192，
  wwarp 前置 → 1112，前置未知 → 1192）。
- 两者不冲突也不需要统一：1192 比 1160 大，外层按 1160 切出来的包一定装得进出口
  上限，两侧都不会切出装不下的段。**本版不动 1192 的封装账。**

## 用例

- `TestSelfcheckVerdict` 新增三格：
  - `634KB/s 出口 + 172KB/s 隧道 → both_low`，并断言 hint 含
    「出口和隧道都低，分不清是节点波动还是转发，先同口径复测」、不含「出口自测够快」；
  - `出口 = 地板（1024KB/s）+ 172KB/s 隧道 → forward_slow`（边界）；
  - `出口 = 地板 − 1 字节 + 172KB/s 隧道 → both_low`（边界另一侧）；
  - 原有 263/249 → `egress_limited`、5MB/172 → `forward_slow` 保留为回归。
- `TestSelfcheckProbeWindowsAligned`：两侧窗口 = 800ms / 2s。
- `TestSelfcheckEgressAge`：没测过时年龄为 0；写入后有非零年龄；`setEgressBps(0)`
  不清基线也不刷新时刻；`setExit` 归零。

## 界面

首页胶囊补一格 `both_low` → 「都慢·先复测」/「Both slow」（灰底，不是红色错误态）。
`EngineBridge` 的 verdict 清单同步补上 `egress_limited` / `both_low`，
自检时机注释从「8 秒」改成实际的 15 秒。

## 没动

- 转发路径本身（tun → 用户态 → netstack）、gVisor 窗口、MTU 分片；
- 1192 封装账与 `nativeOpenVPNMTUFrom` 一族算法；
- `tunnelNeedsRemeasure` 的门槛（地板一半）与 `tunnel_unreachable` 文案；
- `egress_limited` 的 2/3 比例判据。

## 下版判据（下一份日志对着看）

1. 再见 `egress=<地板以下> tunnel=<地板以下>` 时，verdict 必须是 `both_low`，
   hint 里不许出现「出口自测够快」；
2. 出现 `forward_slow` 时，同一行（或紧邻的 `[selfcheck] 出口复测：` 行）里的
   出口读数必须 ≥ 1024KB/s；
3. 出口复测成功时，该行必须写「同窗口复测」；回退时必须写「实测于 Ns 前」；
4. 隧道测速的失败原因里，「测速被取消」出现频率不应因预算 13s/10s 而上升。

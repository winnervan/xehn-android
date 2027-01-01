# 0.2.245 — 建 tun 2.90–3.11s 量化 + 出口校验带 warp=

- 版本：`0.2.245`（versionCode 248）· 分支 `xehn-android`
- 回滚基线：`v0.2.244`；上一版说明 `docs/release-0.2.244.md`
- 背景：0.2.244 真机成功率回到 5/5，4 次缓存命中引擎 6.31–6.78s；本版按 3 点建议

## 1. P0（只加日志不改行为）建 tun 2.90–3.11s 的来源

真机（0.2.244）：`establishTun` #1 22ms，#2–#5（含进程重启后）2.90–3.11s，
全部 `命中第 1/2 组`，占总耗时 31%。

| 日志 | 变化 |
|------|------|
| `[vpn] establishTun 耗时 …` | 追加 `本组 Xms，路由 Ams，关旧 Bms，建接口 Cms` |
| `[vpn] establish 失败（…）` | 同样追加三截耗时 |

读法：
- **routeMs 大（~2.9s）** → 假说成立：`VpnPolicyBuilder.applyRoutePolicy` 在
  bypass-cn 下对 cn-cidrs 的数千网段循环 `b.excludeRoute()`；下一版把 RulePolicy /
  CNCIDRs 传给 mihomo（`startNativeWARPOpenVPNKernel` 现在没传）后再早返回。
- **estMs 大** → 是 `Builder.establish()` 的 IPC，上一版已验证过与 400ms 等待无关。

## 2. P1 出口校验结论带 warp=

`egressLeakFor(exitIP, exitCountry, nodeID, warp)`：warp 取 Cloudflare trace 的
`warp=`，**只进文案不改判定**（三层调用点：`markNativeEgressReady` 的 apply、
`confirmEgressDataPlane` 的 trace；FetchEgressInfo 无 warp → 传空）。

文案三档：

- `warp=on：流量确实走了前置 WARP（真回退，中继没在转发）`
- `warp=off：流量没走前置 WARP（不是 WARP/直连回退；国家不符来自中继出口或 GeoIP 判定）`
- `warp=未取到：分不清是真回退还是中继 GeoIP 不一致`

真机那例会变成：
`出口 IP 14.241.241.129 (VN) 与节点 183.101.245.95 (KR) 不是同一个国家（warp=off：…）`

## 3. P1 剩余主耗时（仅记录）

- 首连「预注册 1994ms」、缓存命中「候选握手 4.6–5.1s」（约 75% 引擎耗时）：未动。

## 关键文件

- `app/.../WarpVpnService.kt`：`establishTunRaw` 的 routeMs / closeMs / estMs
- `engine/egress_leak.go`：`egressLeakFor(..., warp)` + `warpVerdictText`
- `engine/egress_native_openvpn_connect.go`：三处调用点传 warp
- `engine/egress_leak_test.go`：`TestEgressLeakCarriesWarpVerdict`

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿。
- Kotlin / APK 由 CI 编译验证（本地无 Android SDK）。

## 真机验收

1. 连 5 次，`establishTun 耗时` 行出现 `路由 Ams，关旧 Bms，建接口 Cms`；
   #2–#5 的 routeMs 应接近 2.9s（若如此，下一版下沉分流）；
2. 若再发生国家不符熔断，结论里应带 `warp=off` 或 `warp=on`，能区分两类；
3. 成功率仍应 5/5（本版不改任何判定逻辑）。

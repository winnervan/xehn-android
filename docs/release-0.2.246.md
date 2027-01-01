# 0.2.246 — bypass-cn 分流下沉到 mihomo（建 tun 2.9–3.1s 根治）

- 版本：`0.2.246`（versionCode 249）· 分支 `xehn-android`
- 回滚基线：`v0.2.245`；上一版说明 `docs/release-0.2.245.md`

## 实锤（0.2.245 三截日志）

| 轮 | 条件 | 路由 | 建接口 | 总 |
|----|------|------|--------|----|
| #1 | 尚无 cn-cidrs.txt | 2ms | 34ms | 38ms |
| #2–#6 | 文件已落盘 | 89–180ms | 413–922ms | 503–1105ms |
| （0.2.244 峰值） | 文件已落盘 | ~2.9s | — | 3.1s |

根因：`startNativeWARPOpenVPNKernel` 没把 RulePolicy/CNCIDRs 交给 mihomo →
`VpnPolicyBuilder.applyRoutePolicy` 的 bypass-cn 走系统 VPN 侧，对 cn-cidrs.txt
的数千个网段循环 `b.excludeRoute()`，netd 提交路由表慢 12–27 倍。

## 改动（两条必须同时存在，同一提交）

1. **`engine/egress_native_warp_openvpn.go`**：新抽 `nativeObjectRules()`，
   读 `b.rulePolicy`/`b.ruleText`，bypass-cn 时加载 `b.loadCNRoutes()` 与
   `warp.BuiltinCNDomains()`，随 `subout.Options` 传给
   `BuildConfig`（RulePolicy / RuleText / CNCIDRs / CNDomains）。
   订阅模式在 `warpbackend.go:3472-3519` 一直是这么传的，原生路径漏了。
2. **`app/.../VpnPolicyBuilder.kt`**：`applyRoutePolicy(..., forMihomo)` 补早返回
   `if (s.isSubscription || forMihomo)` → 只 `addRoute("0.0.0.0", 0)` 并打
   `分流=…：由内置内核统一按域名与网段执行（系统 VPN 只导 0.0.0.0/0）`。
   `WarpVpnService.establishTunRaw` 的调用点传 `forMihomo`；
   `establishOpenVpnTun`（自研包泵）保持默认 false 不变。

有了规则 mihomo 自己做分流：用户 RuleText → 局域网/`DOMAIN-SUFFIX,cn`/
CNDomains/CIDRs DIRECT → MATCH 走出口，且升级为域名级分流（fake-ip 下）。

## 风险

- 早返回与传规则**必须成对**：只做早返回 = bypass-cn 静默变成全局走隧道。
- 内核侧 CN 规则走 fake-ip + DIRECT，解析用与订阅模式同一套 nameserver 配置。

## 关键文件

- `engine/egress_native_warp_openvpn.go`：`nativeObjectRules` + BuildConfig 传参
- `engine/egress_native_rules_test.go`：两条行为用例
- `app/.../VpnPolicyBuilder.kt`、`WarpVpnService.kt`：`forMihomo` 早返回与调用点

## 验证

- 本地：`gofmt`、`go vet ./...`、`go test -count=1 ./...` 全绿。
- Kotlin / APK 由 CI 编译验证。

## 真机验收

1. 连 5 次：`establishTun 耗时` 行应回到 ~40ms（路由 ~2ms、建接口 ~35ms），
   不再出现 路由 89–180ms / 建接口 413–922ms；
2. 每轮点击日志的「建tun等」从 900–1100ms 回落到 ~50ms；
3. 分流仍正确：国内站点/国内 DNS 走直连（`分流=bypass-cn：由内置内核统一…`），
   国外走出口；日志出现 mihomo 的相应规则命中；
4. 5/5 成功率不变，无新增失败轮。

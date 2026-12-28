# XEHN handoff

## 版本/分支
- 分支 `xehn-android` · 版本 `0.2.231`（versionCode 234）
- 回滚基线：`v0.2.229`（APK sha256 `86be59f670f4ff0c3d2ceb25d384f72f90b667ffd26bbf7d770f879bcee90a89`）；更早 tag/Release 保留不动
- `0.2.230` 未打 tag/未发 Release，其改动并入本版
- 已 push（head `4c2ad24`），CI run `52290706075` 全绿（engine / apk ok，frontlive skipped）；**未打 tag / 未发 Release**（等真机复测）
- 交接归档：上一份 `archive/handoff-0.2.230.md`

## 未完成 / 下一步
1. 真机连续 3 轮复测（装 run `52290706075` 的 `xehn-apk` 产物）：日志出现 `缓存命中`；成功轮 ≤10s；失败轮 ≤30s。
2. 真机通过后才打 tag `v0.2.231`、发 Release（资产 `xehn-0.2.231.apk`）。

## 本版改动（在 0.2.230 上只追加两处修复）
- **端点缓存命中**：成功端点落盘打「WARP 成功端点已存入缓存：ip:port（24h）」；
  下次 `Prefer` 排第一、端口排第一，握手 + 出口校验过即用，耗时行写「缓存命中」；
  缓存端点握手/数据面不通打「改为完整试检」再扫其余候选（`warp/session.go`）。
- **注册失败不重置账号**：主账号/MASQUE/前置/外层四处注册统一 `registerWithRetry`
  （最多 3 次、每次新 client、逐次日志、按外层 deadline 摊短）；有活跃会话时经其
  本地 SOCKS 注册（`warp.SetRegisterProxy`，调用完清空）；注册超时/被墙只用旧凭据，
  不删文件/不清内存账号；`accountRelatedFailure` 排除注册类错误，不再触发重置。
- 行为测试：`engine/warp/cache_hit_test.go`、`engine/warp/register_retry_test.go`、
  `engine/account_failure_test.go`（注册失败不计入账号失败）。

## 风险
- 注册经本地 SOCKS：活跃会话半死时本轮注册尝试可能白等；预注册无会话时直连重试
  3 次，最坏 3 次超时。
- 缓存命中跳过量速：命中端点可能比上一轮慢（用户要求「通了直接用」）。
- 并行宽度 8 的内存/并发登录代价、后台测速断开后仍写一行（0.2.230 遗留）。

## 验收标准
- 连续连 3 轮日志出现「缓存命中」；成功轮 ≤10s；失败轮 ≤30s 报错。
- 注册失败/超时后旧凭据仍在，账号不被重置。

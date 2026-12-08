# 0.2.119 · 把链路结论搬上首页

## 为什么

0.2.116 起引擎已经能在连上 8 秒后打出：

```
[selfcheck] ep=8.6.112.74:2408 proto=awg upstream=10278KB/s tunnel=568KB/s verdict=forward_slow
```

但那条结论只在日志里 —— 用户要判断「该不该换节点」得先分享日志。判据
（`docs/kb-index.md` 那三条）本来就是确定的，不该每次都靠人转述。

## 改了什么

| 层 | 改动 |
|---|---|
| `engine/session.go` | 快照新增 `selfcheck` / `selfcheckDetail` / `selfUpKBps` / `selfTunKBps`；`setExit` 时清空（换了节点，旧判断必须作废） |
| `engine/selfcheck.go` | 算完 verdict 后同时写日志与快照 |
| `EngineBridge.kt` | `VpnState` 增加四个字段，随状态轮询合并；非 connected 时清空 |
| `ui/HomeScreen.kt` | 「系统 VPN / 出口」那一排下面加一行：结论胶囊 + `上游 10.0 MB/s · 隧道 568 KB/s` |

胶囊文案与配色：

| verdict | 文案 | 颜色 | 含义 |
|---|---|---|---|
| `ok` | 链路正常 | 绿（tertiary） | 链够快，慢在服务端 |
| `forward_slow` | 本机转发慢 | 红（error） | 瓶颈在我们这层，换节点无用 |
| `upstream_low` | 上游慢·可换节点 | 黄（secondary） | 端点抽奖/运营商 |
| `tunnel_unreachable` | 隧道测不出数据 | 红 | 不是速度问题，先查连通性 |
| 其它 | 链路待判定 | 灰 | 没有上游基线的会话 |

## 顺手

`ci-status` 分支只保留最近 40 次运行（`record.sh` 里修剪）。这个分支每次推送都会写
1 个 json + 2–4 个 log，不修剪会线性膨胀，手机 `git fetch` 也会变慢。

## 怎么验

装 0.2.119 → 连上 → 等 10 秒 → 首页「系统 VPN」那排下面出现胶囊。
点「分享日志」时仍能看到同一行 `[selfcheck]`，两处是同一个结论。

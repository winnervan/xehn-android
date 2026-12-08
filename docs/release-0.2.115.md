# 0.2.115 · 交付链改造

本版**不改数据面**：引擎逐字节沿用 0.2.114（`engine/` 无改动），只修「代码跑到手机上」这条路。

## 为什么要做

0.2.114 之前的构建链只有一个入口：一台装了 Go 1.27 / NDK 30 / JDK 17 的 Windows 机器，
外加 `tools/*.ps1`。后果有三个，都在这几天的记录里出现过：

- **改动无法验证**：一次 Kotlin 类型错误要等「推上去 → 十几分钟 → 读回日志」，
  而日志只能靠人从网页上抄回来；
- **失败点太靠后**：`go vet` 的 printf 检查失败发生在引擎阶段，但错误信息在
  `.buildlogs/engine3.err.txt` 里只留下一句 `engine go test 失败`，看不出是哪三行；
- **产物不在库里**：`release/` 只有 `.sha256`，没有 APK 本体，装哪个包取决于谁手上还有文件。

## 改了什么

| 位置 | 改动 |
|---|---|
| `.github/workflows/ci.yml` | 取代 `build-apk.yml`。三个 job：`start`（10 秒内落地「开始了」）、`engine`（aar）、`apk`（APK + Release） |
| `.github/scripts/record.sh` | 把每个 job 的状态行与日志末尾 400 行写进 `ci-status` 分支，**不依赖 token/API** |
| `.github/scripts/prepare-ci.sh` | runner 侧把阿里云/腾讯镜像换成官方源；仓库里的构建配置不动 |
| 缓存 | `go build` + `go mod`（按 `engine/go.sum`）、NDK 1.2 GB、`~/.gradle` |
| `keystore/xehn-ci.jks` | 固定 debug 证书；`signingConfigs.ci` 交给 `debug` 变体 |
| `README.md` | 安装章节改为「CI / ci-status / Windows」三条通道 |

## 观测方式（手机可用）

```bash
git fetch origin ci-status
git show FETCH_HEAD:runs/<run-id>.json      # {"state":"ok"|"fail", ...}
git show FETCH_HEAD:runs/<run-id>-apk.log   # 失败时的尾部 400 行
```

`state` 的取值：`started` → `engine-ok` → `ok`；任一步失败落在 `fail`。

## 签名与升级

`debug` 变体改用仓库内固定证书。CI 与任何一台本地机器打出的包指纹一致，可互相覆盖安装。
从 AGP 默认 `~/.android/debug.keystore` 签名的旧版本升级时需要先卸载一次。

## 下一版（0.2.116）候选

1. `go vet` 提为硬门禁（本版先只记录，避免第一天就红）；
2. `engine` 阶段加 `go test ./...`，遇到需要外网的用例按 build tag 排除；
3. `ci-status` 只保留最近 20 次记录，避免分支无限增长。

# 0.2.117 · 把 Psiphon 配置塞回 CI 产物

## 现象

0.2.115 / 0.2.116 装机后，设置 → 导出地区，顶部红字：

```
缺少官方 Psiphon client.config
```

WARP 与 OpenVPN 不受影响，只有 Psiphon 出口起不来。

## 根因

`app/src/main/assets/psiphon/client.config` 是**真凭据**，写在 `.gitignore` 里
（见 `docs/credentials/README.md`）。这套规矩在「Windows 本机构建」下成立 —— 文件就在
本机磁盘上，构建读得到。构建搬到 CI 之后，规矩没变而前提变了：CI 从仓库内容构建，
所以 0.2.115、0.2.116 两个包**从来就没带过这个文件**。

也就是说：不是代码退化，是「凭据不入库」与「构建在云端」这两条同时成立时的必然结果。

## 修法

凭据走独立分支 `ci-secrets`（同仓库、独立历史、只被 CI 读）：

- `apk` job 在 `checkout` 之后、编译之前 clone 该分支，拷贝
  `psiphon/client.config` → `app/src/main/assets/psiphon/`；
- 文件内容取自用户手里的 `xehn-0.2.36.apk`（`assets/psiphon/client.config`，
  9,231 字节，SponsorId `1BC527D3D09985CF`）—— 就是 0.2.36 那个「不报错」的版本；
- 构建末尾用 `unzip -l` 自证 APK 里确实有这条资源，写进 `apk.log`；
- 主干提交树里依旧没有该文件，`git ls-files | grep client.config` 仍为空。

## 怎么验

装 0.2.117 → 设置 → 出口地区：红字消失；选一个地区能起 Psiphon 出口。

自证（不用装也能看）：

```bash
git fetch origin ci-status
git show FETCH_HEAD:runs/<run-id>-apk.log | grep psiphon
# APK 内含 psiphon/client.config ✓
```

## 遗留

- 若以后 `account.json` 也走同一路子（随包内置 WARP 账号），在 `ci-secrets` 分支加
  `account.json`，注入步骤已经按「按需拷贝」写好；
- 缺配置时的 UI 仍然会列地区再报错，下一步可以改成「先提示缺配置，不列地区」。

# ci-secrets（CI 专用真凭据）

这个分支只做一件事：给 **CI** 提供不能进主干的真凭据。

主干仓库有明确的规矩（见 `docs/credentials/README.md`）：`assets/account.json` 与
`assets/psiphon/client.config` 是真实凭据，**不入库**。这条规矩对着 Windows 本机构建
一直成立 —— 文件就在本机磁盘上。但一旦构建搬到 GitHub Actions，「不在库里」就等于
「不在包里」：CI 打出来的 APK 会缺 Psiphon 配置，用户看到的是

    出口地区：缺少官方 Psiphon client.config

（0.2.115 / 0.2.116 就是这个状态。）

所以凭据放这里：独立分支、独立历史，CI 在 `apk` job 里 clone 下来、拷进
`app/src/main/assets/psiphon/`，用完即弃，主干的提交树里永远看不到它。

- 分支只被 CI 读，没有任何自动化写它；
- 换配置 = 直接改这个分支的文件，下一次构建生效；
- 仓库是私有的；能读这个分支的人本来就能读 Release 里的 APK，没有扩大暴露面。

## 内容

| 路径 | 来源 |
|---|---|
| `psiphon/client.config` | 从用户手里的 `xehn-0.2.36.apk`（`assets/psiphon/client.config`）解出，9,231 字节，SponsorId `1BC527D3D09985CF` |

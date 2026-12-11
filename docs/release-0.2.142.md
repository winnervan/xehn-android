# 0.2.142 · 真正补上 v1 签名（AGP 的开关没生效）

## 事实

0.2.140 已经在 `signingConfigs.ci` 里写了：

```kotlin
enableV1Signing = true
enableV2Signing = true
enableV3Signing = true
```

但 0.2.141 的构建自证（CI 里新加的 `apksigner verify -v`）说明它**没有生效**：

```
Verified using v1 scheme (JAR signing): false      ← 还是没有
Verified using v2 scheme (APK Signature Scheme v2): true
Verified using v3 scheme (APK Signature Scheme v3): true
```

AGP 8.7.3 在 `minSdk = 24` 时会忽略这个开关（v1 只对 API < 24 有意义，AGP 直接不生成）。
而「没有签名文件，安装不了」正是缺 v1 的表现——部分安装入口只认 JAR 签名。

## 改法：CI 里用 apksigner 原地重签

不再依赖 AGP 的开关，构建完直接重签，三档各自显式打开：

```bash
apksigner sign \
  --ks keystore/xehn-ci.jks --ks-pass pass:… --ks-key-alias xehn --key-pass pass:… \
  --v1-signing-enabled true --v2-signing-enabled true --v3-signing-enabled true \
  xehn-0.2.142.apk
```

证书与 0.2.115 起完全一致（`d8dd504d…`），所以仍然能覆盖安装旧版本。

## 验收（这次是硬证据）

CI 日志里必须出现：

```
Verified using v1 scheme (JAR signing): true
Verified using v2 scheme (APK Signature Scheme v2): true
Verified using v3 scheme (APK Signature Scheme v3): true
```

v1 仍是 false 就说明重签没执行到，属于 CI 步骤顺序问题，需要再查。

## 安装建议

- 用 Release 页面的 `apk.sha256` 核对下载完整性（约 90 MB，手机浏览器常断）：
  `sha256sum xehn-0.2.142.apk`
- 若系统提示「签名不一致」，先卸载旧版再装（0.2.114 及更早用的是 AGP 默认证书）。

# 0.2.140 · 补上 v1 签名（「没有签名文件，安装不了」）

## 现象

用户装 0.2.139 时被拒：**「没有签名文件，安装不了」**。而 CI 里 apksigner 明明通过：

```
V2 Signer: certificate DN: CN=xehn-android CI, OU=dev, O=xehn, L=CN, C=CN
V2 Signer: certificate SHA-256 digest: d8dd504d…
```

只有 **V2**，没有 V1。

## 原因

AGP 按 minSdk 决定签名方案：`minSdk = 24` 时默认只签 v2/v3，产物里没有
`META-INF/*.SF / *.RSA`（v1 签名块）。系统 PackageManager 装得了，但一部分
**安装入口**会坚持检查 v1 并直接拒装 —— 手机自带文件管理器、MT 管理器、
某些省电/清理工具的安装页都属于这一类。用户遇到的就是这个。

## 改法

`signingConfigs.ci` 显式打开三种：

```kotlin
enableV1Signing = true
enableV2Signing = true
enableV3Signing = true
```

v1 只多一个 META-INF 签名块（几百 KB），换「任何入口都能装」。

CI 自证也加了一行：除了证书指纹，还会打印 `Verified using v1/v2/v3 scheme`，
并对 minSdk 24 跑一次 `apksigner verify`。

## 如果还是装不上，先排除下载不完整

APK 约 90 MB，手机浏览器断点续传失败很常见。用 Release 里的 `apk.sha256` 对照：

```
sha256sum xehn-0.2.140.apk    # 应与 Release 页面 apk.sha256 一致
```

不一致就是文件没下完整，重新下载即可（与签名无关）。

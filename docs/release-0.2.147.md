# 0.2.147 · 把 v1 签名真正做出来（minSdk 24 → 23）

## 现象（用户截图，2026-12-11 17:0x）

```
安装失败
解析失败：安装包没有签名文件
Xehn 版本号 0.2.146 | 89.8 MB | 来自"Chrome"
```

文件大小 94,153,786 字节 = 89.8 MiB，与 Release 上的完全一致 —— **不是下载不完整**。
是这个 ROM 的安装器坚持要 v1（JAR）签名，而我们的包只有 v2/v3：

```
Verified using v1 scheme (JAR signing): false
Verified using v2 scheme (APK Signature Scheme v2): true
Verified using v3 scheme (APK Signature Scheme v3): true
```

## 前面三次尝试都失败，原因已查清

| 版本 | 做法 | 结果 |
|---|---|---|
| 0.2.140 | `enableV1Signing = true` | AGP 8.7.3 在 minSdk=24 下忽略它 |
| 0.2.142 | CI 里 `apksigner sign --v1-signing-enabled true` | 产物仍是 v1: false |
| 0.2.144 | 先 `jarsigner`（日志有 `jar signed.`）再 apksigner | apksigner 又把 v1 抹掉 |

根因：**AGP/apksigner 都以 APK 的 minSdkVersion 决定要不要 v1**，minSdk=24 时一律不出。

## 改法：把 minSdk 降到 23

AGP 只在 `minSdk < 24` 时生成 v1 块。23 与 24 对运行时没有任何区别：

- 引擎 aar 仍按 `-androidapi 24` 编（gomobile 侧不动）；
- 真实设备是 Android 15，远高于 23；
- v1 只是一个额外签名块（几百 KB），换来「这个安装器也能装」。

CI 的 `apksigner verify -v` 会直接给出证据，下一版日志里应当看到：

```
Verified using v1 scheme (JAR signing): true
Verified using v2 scheme (APK Signature Scheme v2): true
Verified using v3 scheme (APK Signature Scheme v3): true
```

## 如果这一版还报同样的错

那就不是 v1 的事，而是该 ROM 的安装器在读 `META-INF` 时被别的东西挡住。
到时候请截「应用信息 → 版本」页，或改用系统「文件管理」长按安装试一次 ——
两条入口走的解析器不同，能定位到底是哪一个环节拒绝。

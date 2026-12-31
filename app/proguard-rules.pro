# gomobile 生成的类由 JNI 反向引用，名字不能被改。
-keep class com.xiaohe.engine.** { *; }
-keep interface com.xiaohe.engine.** { *; }
-keepclassmembers class com.xiaohe.engine.** { *; }

# Go 运行时通过 JNI 回调 LogSink / Protector / TunProvider / RegionProbeSink，
# 实现类（含匿名/内部类）的这几个回调方法不能改名删掉。
-keepclassmembers class * implements com.xiaohe.engine.LogSink {
    public void onLog(java.lang.String);
}
-keepclassmembers class * implements com.xiaohe.engine.Protector {
    public boolean protect(int);
}
-keepclassmembers class * implements com.xiaohe.engine.TunProvider {
    public int establishTun(java.lang.String, int, java.lang.String, java.lang.String, int);
}
-keepclassmembers class * implements com.xiaohe.engine.RegionProbeSink {
    public void onRegionProbe(java.lang.String, long, long, boolean, java.lang.String);
}

# 0.2.238：不再把整个 com.xiaohe.vpn.** 全量 keep。
#
# 旧规则 `-keep class com.xiaohe.vpn.** { *; }` + `-keepclassmembers ... { *; }`
# 等于让 R8 对应用自己的全部类、全部字段、全部方法一行都不能删、不能改名：
# APK 变大，类加载与启动也更慢（应用代码 12k+ 行 Kotlin，绝大多数只被直接调用）。
# 应用侧没有反射用法（没有 Class.forName / getDeclared* / 序列化框架），
# 需要保留的只有清单里声明的组件（MainActivity / WarpVpnService /
# VpnQuickTileService），AGP 会按 AndroidManifest 自动生成对应的 keep 规则。
# 回调实现类由上面的 -keepclassmembers 按接口签名保住。

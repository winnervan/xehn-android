#!/usr/bin/env bash
# CI 侧的环境适配。不改仓库里的构建配置，只改 runner 上的工作副本。
#
# 两处差异都来自「本机在国内、runner 在海外」：
#   1. 仓库的 Gradle wrapper 走腾讯镜像；runner 上直连 services.gradle.org 更快。
#   2. settings.gradle.kts 把阿里云镜像排在官方源前面；runner 上反过来。
set -eux

SDK_ROOT="${SDK_ROOT:-/usr/local/lib/android/sdk}"
export PATH="$SDK_ROOT/cmdline-tools/latest/bin:$PATH"

yes | sdkmanager "platforms;android-35" "build-tools;35.0.0" >/dev/null 2>&1 || true
echo "sdk.dir=$SDK_ROOT" > local.properties

python3 - "$@" <<'PY'
import pathlib, sys

p = pathlib.Path("settings.gradle.kts")
s = p.read_text(encoding="utf-8")
mirrors = ('maven("https://maven.aliyun.com/repository/google")\n'
           '        maven("https://maven.aliyun.com/repository/public")\n')
official = "google()\n        mavenCentral()\n"
needle = mirrors + official
if needle in s:
    s = s.replace(needle, official + mirrors, 1)
    p.write_text(s, encoding="utf-8")
    print("settings.gradle.kts: 官方源已提到前面")
else:
    print("settings.gradle.kts: 仓库顺序与预期不同，跳过（不视为失败）")

w = pathlib.Path("gradle/wrapper/gradle-wrapper.properties")
t = w.read_text(encoding="utf-8")
if "mirrors.cloud.tencent.com" in t:
    w.write_text(t.replace("mirrors.cloud.tencent.com/gradle/",
                           "services.gradle.org/distributions/"), encoding="utf-8")
    print("wrapper: 已切到官方发行源")
PY

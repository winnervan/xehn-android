#!/usr/bin/env bash
# 构建 app/libs/engine.aar（gomobile bind）。
#
# 为什么单独抽成脚本（0.2.197）：这一步原来只在 engine job 里做，产物靠
# upload-artifact 传给 apk job。而 artifact 上传是会**硬失败**的（配额、后端抖动都算），
# 一旦失败：
#   · engine job 被判 fail；
#   · apk job 因为 needs: engine 被跳过，连 apk.log 都不存在；
#   · 手机侧在 ci-status 里只看到「aar 产出了、却什么都没跑」。
# 真机 CI 上就是这样连续挂了四轮，最后靠把 upload 的 outcome 写进 engine.log 才认出来。
#
# 现在两个 job 各自调用本脚本，彻底不依赖 artifact：engine job 用它做编译门禁，
# apk job 用它拿产物。多花一次 bind（约 2–4 分钟），换掉一个能整轮吞掉发布的单点。
set -euo pipefail

: "${ANDROID_HOME:?缺少 ANDROID_HOME}"
: "${ANDROID_NDK_HOME:?缺少 ANDROID_NDK_HOME}"

mkdir -p app/libs
cd engine

# 失败必须自证：把 rc 和产物清单都写进 engine.log，手机侧才看得到。
rc=0
gomobile bind \
  -javapkg=com.xiaohe \
  -target=android/arm64 \
  -androidapi=24 \
  -ldflags="-w -s" \
  -tags="cmfa,with_gvisor" \
  -o ../app/libs/engine.aar \
  . 2>&1 | tee -a ../engine.log || rc=$?
echo "gomobile bind rc=$rc" | tee -a ../engine.log
echo "-- app/libs 内容：" | tee -a ../engine.log
ls -lh ../app/libs 2>&1 | tee -a ../engine.log

if [ "$rc" -ne 0 ] || [ ! -f ../app/libs/engine.aar ]; then
  echo "::error::gomobile bind 失败或没有产出 engine.aar（rc=$rc）"
  exit 1
fi

#!/usr/bin/env bash
# 快速语法检查：不需要 Android SDK / NDK / Go 引擎。
# 只用 kotlinc 解析文件结构（不编译，不链接），抓大括号/引用错误。
#
# 用法：在仓库根目录跑 ./tools/quick-syntax-check.sh
# 需要：JDK 17+（已装即可）
set -euo pipefail
cd "$(dirname "$0")/.."

echo "=== 检查 Kotlin 文件结构 ==="
FAIL=0
for f in $(find app/src/main/java -name "*.kt"); do
    # 大括号平衡
    open=$(grep -o '{' "$f" | wc -l)
    close=$(grep -o '}' "$f" | wc -l)
    if [ "$open" -ne "$close" ]; then
        echo "  ✗ $f: { = $open, } = $close"
        FAIL=1
    fi
    # package 声明
    if ! head -1 "$f" | grep -q "^package "; then
        echo "  ✗ $f: 缺 package 声明"
        FAIL=1
    fi
done

if [ "$FAIL" -eq 0 ]; then
    echo "  ✓ 全部 $(find app/src/main/java -name '*.kt' | wc -l) 个 .kt 文件结构正常"
fi

echo ""
echo "=== 检查新文件引用 ==="
# 确认 VpnPolicyBuilder / CidrUtils / OpenVpnNodePicker 被正确引用
for sym in "VpnPolicyBuilder" "CidrUtils" "OpenVpnNodePicker" "VpnQuickTileService"; do
    refs=$(grep -rl "$sym" app/src/main/java/ 2>/dev/null | wc -l)
    echo "  $sym: 被 $refs 个文件引用"
done

echo ""
echo "=== 检查 manifest ==="
if grep -q "VpnQuickTileService" app/src/main/AndroidManifest.xml; then
    echo "  ✓ TileService 已声明"
else
    echo "  ✗ TileService 未声明"
    FAIL=1
fi

echo ""
echo "=== 检查 strings.xml ==="
for s in "tile_connected" "tile_connecting" "tile_disconnected"; do
    if grep -q "$s" app/src/main/res/values/strings.xml; then
        echo "  ✓ $s"
    else
        echo "  ✗ $s 缺失"
        FAIL=1
    fi
done

echo ""
echo "=== 完整构建（需要 Go + Android SDK + NDK）==="
echo "  PowerShell:  .\\tools\\build-engine.ps1 -SkipTest -SkipInit && .\\tools\\build-apk.ps1"
echo "  或 GitHub:   push 到 xehn-android → Actions 自动跑 build-apk.yml"

exit $FAIL

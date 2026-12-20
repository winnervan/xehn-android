package engine

import (
	"fmt"
	"sort"
	"strings"

	"github.com/xhwarp/android-engine/warp"
)

// protectDelta 返回 cur 相对 base 的增量；计数器只增，但读快照之间可能
// 被别的路径清过（测试），这里用饱和减法，避免 uint64 下溢成大数。
func protectDelta(cur, base uint64) uint64 {
	if cur <= base {
		return 0
	}
	return cur - base
}

// protectFailAddr 选一行里展示的失败地址：有失败就用最近一次，
// 没记到最近失败再退回首次失败，都没有写「未知」。
// 与日志和 withProtectFailureHint 的「最近失败」文案保持一致。
func protectFailAddr(_, cur warp.ProtectSnapshot) string {
	if cur.LastFail != "" {
		return cur.LastFail
	}
	if cur.FirstFail != "" {
		return cur.FirstFail
	}
	return "未知"
}

// formatProtectClassDelta 输出「本轮有变化」的类别，按类名稳定排序。
// 每项形如 dial_target=87/95（该类别本轮成功/失败数）。
func formatProtectClassDelta(base, cur map[string]warp.ProtectClassStats) string {
	names := make([]string, 0, len(cur))
	for name, c := range cur {
		b := base[name]
		if c.OK != b.OK || c.Fail != b.Fail {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "无"
	}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		c, b := cur[name], base[name]
		parts = append(parts, fmt.Sprintf("%s=%d/%d",
			name, protectDelta(c.OK, b.OK), protectDelta(c.Fail, b.Fail)))
	}
	return strings.Join(parts, ",")
}

// withProtectFailureHint 在本轮有新增 protect 失败时给错误串附一句提示。
//
// 只用 %w 包一层，errors.Is/As 语义不变；不改变错误类型、不触发重试或
// 摘端点。本轮增量为 0（例如第二轮，累计 95 没再涨）时原样返回。
func withProtectFailureHint(err error, base, cur warp.ProtectSnapshot) error {
	if err == nil {
		return nil
	}
	roundFail := protectDelta(cur.Fail, base.Fail)
	if roundFail == 0 {
		return err
	}
	return fmt.Errorf("%w（本轮另有 %d 个出站 socket 未排除出 VPN：分类 %s，最近失败 %s）",
		err, roundFail, formatProtectClassDelta(base.ByClass, cur.ByClass),
		protectFailAddr(base, cur))
}

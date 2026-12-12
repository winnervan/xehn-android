//go:build !android

package warp

import (
	"errors"
	"syscall"
)

// 桌面平台没有 VpnService 会把自己的 socket 抓走，所以这里是空操作。
//
// 也**不记保护统计**：桌面上每个 socket 都「不需要保护」，把它记成成功或失败
// 都只会污染诊断数字（真机上那行 `[protect]` 才是有效证据）。
func protectControl(syscall.RawConn, string) error { return nil }

// 桌面平台没有 VpnService 交出来的 tun fd，也就没有需要兜底关闭的对象。
// 各平台的 syscall.Close 签名不一样（Windows 收 Handle），这里刻意不做转换。
func closeFD(int) error {
	return errors.New("当前平台没有 VpnService 的 tun fd")
}

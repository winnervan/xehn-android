//go:build android

package warp

import "syscall"

// protectControl excludes a socket from the VPN at the moment it is created.
//
// Doing it inside ListenConfig.Control (rather than after the fact) is the
// difference between working and not: an unprotected socket's first packet is
// already routed back into our own tun, so the handshake goes nowhere and the
// failure is invisible from the UI.
//
// 0.2.159：把 p.Protect 的返回值也记下来（noteProtect）。以前它被直接丢弃，
// 于是「保护失败」和「保护成功」在日志里长得一模一样 —— 而这两种情况的故障
// 外观都是「握手成功但收不到任何回包」。
func protectControl(c syscall.RawConn, address string) error {
	p := currentProtector()
	if p == nil {
		return nil
	}
	return c.Control(func(fd uintptr) {
		noteProtect(p.Protect(int(fd)), address)
	})
}

// closeFD 关闭一个还没有被任何设备接管的 tun fd。见 tunfd.go 的所有权说明。
func closeFD(fd int) error {
	return syscall.Close(fd)
}

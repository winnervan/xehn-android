package warp

// 前置专用 WARP 账号（0.2.158）。
//
// 背景（真机 0.2.157 日志，2026-12-12 06:2x）：WARP+OpenVPN 这条路上，前置先由
// 本引擎自己的 netstack 会话握手并测速（实测 8–18 MB/s，说明端点没问题），然后把
// 同一个端点**移交**给内核的 wireguard 出站。移交时我们关掉自己的会话、内核用
// **同一把私钥**重新握手。日志里于是出现这种循环：
//
//	[WG](warp-base) peer(...) - Sending keepalive packet
//	[WG](warp-base) peer(...) - Retrying handshake because we stopped hearing back after 15 seconds
//	[WG](warp-base) peer(...) - Received handshake response
//	…每 15 秒一次，持续 30–40 秒…
//	OpenVPN 出口：中继 jp-61.23.152.58-1643 未能起来（出口在 32s 内没能开始转发: Timeout）
//
// 这正是代码注释里早就写过的陷阱：「Cloudflare 同一把私钥绝不同时存在两条会话
// 互踢」。本地 Close() 只是关掉我们的 socket，**服务端那条会话不会立刻消失**
// （RejectAfterTime 是 180 秒）。于是同一把公钥在两处出现：服务端在「旧会话」和
// 「新会话」之间来回踢，表现就是 keepalive 有去无回、握手能成功但数据被吞，
// 而冷启动（没有旧会话）的那一轮就一切正常 —— 与真机「有时 10 秒就连上、
// 有时 3 个中继全超时」的概率性完全对得上。
//
// 解法：给内核前置**另一台 WARP 设备**（独立私钥/地址）。两条会话从此是不同的公钥，
// 不再互踢；自研 netstack 那一条随用随关，也不影响内核这条的稳定性。
//
// 代价：多一次注册（每台设备一次，落盘缓存），以及多一个 WARP 设备配额。
// 注册失败就回落到主账号（行为与 0.2.157 一致，只是会继续偶发抖动）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

// frontCredsName 是前置专用账号的凭据文件名，与主账号同目录。
const frontCredsName = "front.json"

var (
	frontAcctMu sync.Mutex
	frontAcct   account
)

// setFrontAccount 记录前置专用账号（空 account 表示没有，回落主账号）。
func setFrontAccount(a account) {
	frontAcctMu.Lock()
	defer frontAcctMu.Unlock()
	frontAcct = a
}

// frontAccountSnapshot 读当前前置专用账号的副本。
func frontAccountSnapshot() account {
	frontAcctMu.Lock()
	defer frontAcctMu.Unlock()
	return frontAcct
}

// FrontAccountReady 报告内核前置是否已有专用账号。
//
// 只用于日志/诊断：没有专用账号时连接照常可用（回落主账号），只是会偶发抖动。
func FrontAccountReady() bool {
	a := frontAccountSnapshot()
	return a.PrivateKey != "" && a.PeerPublicKey != ""
}

// EnsureFrontAccount 加载或注册前置专用账号。
//
// 幂等：文件在就直接用；不在就现注册并落盘。失败返回 error，但**调用方不应因此
// 让连接失败** —— 回落主账号仍然能连（见包注释）。
func EnsureFrontAccount(ctx context.Context, workDir string, report func(string)) error {
	if report == nil {
		report = func(string) {}
	}
	if workDir == "" {
		return errors.New("前置专用账号：工作目录为空")
	}
	path := filepath.Join(workDir, frontCredsName)
	if a, err := loadAccount(path); err == nil && a.PrivateKey != "" && a.PeerPublicKey != "" {
		setFrontAccount(a)
		report("前置专用账号已就绪（内核前端不再与自研会话共用私钥）")
		return nil
	}
	// 最多试 3 次、有已通代理先走代理（0.2.230）；失败时旧的专用账号文件
	// （如果有）保持不变。
	a, err := registerWithRetry(ctx, registerTimeout, report, func(rctx context.Context, c *http.Client) (account, error) {
		return registerWARP(rctx, c)
	})
	if err != nil {
		return fmt.Errorf("注册前置专用账号失败: %w", err)
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = saveAccount(path, a)
	setFrontAccount(a)
	report("已注册前置专用账号（内核前端的 wireguard 用它，避免同一把私钥两条会话互踢）")
	return nil
}

// ResetFrontAccount 丢掉前置专用账号（握手连续失败时由上层重置，下次重新注册）。
//
// 只清内存：磁盘那份可能是被 Cloudflare 判死的设备，下次 EnsureFrontAccount 会
// 直接读回它 —— 所以连同文件一起删掉才叫「重置」。
func ResetFrontAccount(workDir string) {
	setFrontAccount(account{})
	if workDir == "" {
		return
	}
	_ = os.Remove(filepath.Join(workDir, frontCredsName))
}

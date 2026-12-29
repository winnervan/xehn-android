package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestAccountAttemptTimeoutAndRecoveryPreserveCredentials(t *testing.T) {
	b := &warpBackend{workDir: t.TempDir(), accountJSON: "fixture", accountFailStreak: 1}
	if err := os.WriteFile(b.accountPath(), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	b.ArmRecoveryAttempt()
	b.lastLocalFailureReset = time.Now().Add(-time.Minute)
	for _, err := range []error{
		errors.New("首次恢复尚未连通"),
		fmt.Errorf("连接超时（预算 15s 内没能连上）：WARP 前置隧道建立失败: %w", context.DeadlineExceeded),
		errors.New("WARP 前置隧道建立失败: context deadline exceeded"),
		errors.New("前置探测：Timeout"), errWarpBaseNoDataPlane,
	} {
		b.beginConnectAttempt()
		if b.finishAccountAttempt(err) || b.accountFailStreak != 0 || b.recoveryAttemptActive {
			t.Fatalf("误计账号失败或未退出恢复态：%v", err)
		}
	}
	if raw, err := os.ReadFile(b.accountPath()); err != nil || string(raw) != "fixture" || b.accountJSON != "fixture" || b.AccountResetCount() != 0 {
		t.Fatal("超时后未保留旧账号")
	}
	rejected := errors.New("设备凭据被注销")
	if b.finishAccountAttempt(rejected) || !b.finishAccountAttempt(rejected) || b.AccountResetCount() != 1 {
		t.Fatal("明确的凭据拒绝仍应连续两次后重置")
	}
}

// 0.2.194：真机 0.2.193 一次会话连着删了三次 WARP 账号，而前置心跳每轮都是通的。
//
// 旧判据是 `strings.Contains(err.Error(), "OpenVPN 节点")`，真实错误文本却是
// **「OpenVPN 中继」** —— 一个字之差，排除永远匹配不上。
func TestAccountRelatedFailureOpenVPNRelayIsNotAccount(t *testing.T) {
	// 真机原文（0.2.193，2026-12-15 05:xx），三种窗口各一条。
	real := []string{
		`试了 3 个 OpenVPN 中继都没能开始转发（最后一个错误：` +
			`出口在 20s 内没能开始转发: Timeout → http://1.1.1.1/）`,
		`试了 3 个 OpenVPN 中继都没能开始转发（最后一个错误：` +
			`出口在 8s 内没能开始转发: Timeout → https://1.1.1.1/cdn-cgi/trace）`,
		`试了 3 个 OpenVPN 中继都没能开始转发（最后一个错误：` +
			`出口在 8s 内没能开始转发: Timeout → http://8.8.8.8/）`,
		// 0.2.234：候选握手 8 秒总预算用尽，同样是中继的事，不该丢账号。
		"候选握手总预算 8s 用尽（OpenVPN 中继未能在预算内通过握手）：候选握手总预算用尽",
		// 旧判据唯一能匹配上的那种措辞，不能因为改判据而丢掉。
		"没有可用的 OpenVPN 节点",
	}
	for _, m := range real {
		if accountRelatedFailure(m, false) {
			t.Errorf("OpenVPN 中继失败不该算账号失败：%s", m)
		}
	}
}

// 反例方向：**真的**账号问题的形态必须仍然计入，否则兜底逻辑就废了。
//
// Cloudflare 注销设备后，用旧凭据握手会一直失败，表象和「网络不通」一样 ——
// 这条兜底是它存在的唯一理由。
func TestAccountRelatedFailureStillCatchesRealAccountIssues(t *testing.T) {
	real := []string{
		"WARP 前置隧道建立失败: 在 1m0s 内没有找到可用端点（试了 3 次）", // 含「可用端点」→ 排除
	}
	for _, m := range real {
		if accountRelatedFailure(m, false) {
			t.Errorf("含「可用端点」的失败不该算账号：%s", m)
		}
	}
	// 真正与账号有关、不含任何排除词的失败，必须计入。
	must := []string{
		"WARP 前置隧道建立失败: 握手被拒",
		"设备凭据被注销",
	}
	for _, m := range must {
		if !accountRelatedFailure(m, false) {
			t.Errorf("这条应该算账号失败：%s", m)
		}
	}
	// 空消息按「与账号有关」处理：没有证据时宁可不删账号？
	// 反过来 —— 没有消息也不该触发删除。这里选「计入」是保持旧行为（err != nil 且不匹配）。
	if !accountRelatedFailure("", false) {
		t.Error("空消息保持旧行为：计入")
	}
}

// 用户点断开是最常见的「失败」，永远不能算账号问题。
func TestAccountRelatedFailureIgnoresCancel(t *testing.T) {
	if accountRelatedFailure("context canceled", true) {
		t.Error("用户点断开的 canceled 不能计入账号失败")
	}
	if accountRelatedFailure("随便什么", true) {
		t.Error("canceled 优先于文本判据")
	}
	// 文本里带 canceled 但没传 flag 时，仍按文本走（不误伤非取消场景）。
	if !accountRelatedFailure("context canceled", false) {
		t.Error("没有 canceled 标记时按文本判据走")
	}
}

// 0.2.230：注册失败不许重置账号。
//
// 注册打的是 Cloudflare 登记接口，超时/被墙只是「现在登记不上」，与本地
// 那份旧凭据有没有效无关。把它计入账号失败，连续两轮超时就会删掉旧凭据 ——
// 正是用户明确不接受的「注册失败重置账号」。
func TestAccountRelatedFailureExcludesRegistrationFailures(t *testing.T) {
	reg := []string{
		`注册 WARP 账号失败（POST /reg: Post "https://api.cloudflareclient.com/v0a4005/reg": context deadline exceeded）；可在电脑上跑 warpscout register 生成 account.json 后导入`,
		`注册 WARP 账号失败：MASQUE 注册失败: 登记 ECDSA 公钥超时`,
		`注册前置专用账号失败: PATCH /reg/abc: i/o timeout`,
		`账号注册失败: HTTP 403`,
	}
	for _, m := range reg {
		if accountRelatedFailure(m, false) {
			t.Errorf("注册失败不该算账号失败（不能清旧凭据）：%s", m)
		}
	}
}

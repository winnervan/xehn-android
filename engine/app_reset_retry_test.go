package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/warp"
)

func TestRegistrationFailureStopsNodeRotation(t *testing.T) {
	e := NewEngine(t.TempDir())
	for _, registration := range []bool{true, false} {
		failure := fmt.Errorf("中继失败")
		if registration {
			failure = fmt.Errorf("前置: %w", warp.ErrRegistration)
		}
		e.setBackend(&resetFakeBackend{err: failure})
		if err := e.Connect("awg", "", false, false, 1280); err != nil {
			t.Fatal(err)
		}
		if s := waitState(t, e, StateError, 2*time.Second); s.RegistrationFailed != registration {
			t.Fatalf("注册信号错误或污染了下一轮: %+v", s)
		}
	}
	svc, err := readAppFile("WarpVpnService.kt")
	if err != nil {
		t.Fatal(err)
	}
	guard := strings.Index(svc, "EngineBridge.state.value.registrationFailed")
	rotate := strings.Index(svc, "if (snap.accountReset && !resetRetryUsed)")
	if guard < 0 || guard >= rotate || !strings.Contains(svc[guard:rotate], "teardownAfterFailure(\"账号注册失败") {
		t.Fatal("注册失败必须在任何节点重试之前终止连接")
	}
}

// TestAppAccountResetRetryAndLocalRetryWiring 守住 0.2.226 的 App 侧接线：
//   - 收到账号重置信号后只给一次 resetRetry，不消耗节点名额、清空已试集合；
//   - 本地会话失效时重建并退回名额，但有次数上限；
//   - EngineBridge 把快照里的两个新信号读进 VpnState。
func TestAppAccountResetRetryAndLocalRetryWiring(t *testing.T) {
	svc, err := readAppFile("WarpVpnService.kt")
	if err != nil {
		t.Fatalf("读 WarpVpnService.kt 失败: %v", err)
	}
	for _, want := range []string{
		"WARP 账号已重置，允许一次新的连接尝试",
		"if (snap.accountReset && !resetRetryUsed)",
		"resetRetryUsed = true",
		"attempts = (attempts - 1).coerceAtLeast(0)",
		"tried.clear()",
		"LOCAL_FAILURE_MAX_RETRIES",
		"if (snap.localSessionFailure && localRetries < LOCAL_FAILURE_MAX_RETRIES)",
		"本地会话失效，重建系统 VPN 后重试",
	} {
		if !strings.Contains(svc, want) {
			t.Fatalf("WarpVpnService.kt 缺 0.2.226 接线片段：%s", want)
		}
	}
	if n := strings.Count(svc, "resetRetryUsed = true"); n != 1 {
		t.Fatalf("resetRetry 只允许一次，源码里 resetRetryUsed = true 出现 %d 次", n)
	}
	if strings.Index(svc, "if (snap.accountReset && !resetRetryUsed)") >
		strings.Index(svc, "attempts = (attempts - 1).coerceAtLeast(0)") {
		t.Fatal("resetRetry 判断必须在退回名额之前")
	}

	eb, err := readAppFile("EngineBridge.kt")
	if err != nil {
		t.Fatalf("读 EngineBridge.kt 失败: %v", err)
	}
	for _, want := range []string{
		`accountReset = o.optBoolean("accountReset", false)`,
		`accountResetCount = o.optInt("accountResetCount", accountResetCount)`,
		`localSessionFailure = o.optBoolean("localSessionFailure", false)`,
		"val accountReset: Boolean = false",
		"val localSessionFailure: Boolean = false",
	} {
		if !strings.Contains(eb, want) {
			t.Fatalf("EngineBridge.kt 缺 0.2.226 字段解析：%s", want)
		}
	}
}

// TestAppConnectedLocalRecoverWiring 守住 0.2.227：已连接阶段本地失效走看门狗
// 快速重建，并且断网恢复时先等物理网络可用、再等稳定时间，避免刚恢复就批量判死。
func TestAppConnectedLocalRecoverWiring(t *testing.T) {
	svc, err := readAppFile("WarpVpnService.kt")
	if err != nil {
		t.Fatalf("读 WarpVpnService.kt 失败: %v", err)
	}
	for _, want := range []string{
		"val localFailure = snapshot.localSessionFailure",
		"本地会话失效（旧 socket/网络不可达），自动重建",
		"LOCAL_RECOVER_SETTLE_MS",
		"hasUsablePhysicalNetwork()",
		"当前没有可用物理网络，等待网络恢复后再重建",
	} {
		if !strings.Contains(svc, want) {
			t.Fatalf("WarpVpnService.kt 缺 0.2.227 本地失效恢复接线：%s", want)
		}
	}
}

// TestAppLocalRecoveryFreeAttemptWiring 钉住 0.2.228：本地失效恢复的首次尝试
// 带 EXTRA_LOCAL_RECOVERY 标记，失败时退回 3 节点名额且只免一次。
func TestAppLocalRecoveryFreeAttemptWiring(t *testing.T) {
	svc, err := readAppFile("WarpVpnService.kt")
	if err != nil {
		t.Fatalf("读 WarpVpnService.kt 失败: %v", err)
	}
	for _, want := range []string{
		"EXTRA_LOCAL_RECOVERY",
		"putExtra(EXTRA_LOCAL_RECOVERY, localFailure)",
		"recoveryFreePending = localRecovery",
		"首次恢复尝试失败不占节点名额",
		"if (!freeRetry) attempts = (attempts - 1).coerceAtLeast(0)",
	} {
		if !strings.Contains(svc, want) {
			t.Fatalf("WarpVpnService.kt 缺 0.2.228 恢复首次尝试免名额接线：%s", want)
		}
	}
}

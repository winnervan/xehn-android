package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/xhwarp/android-engine/subout"
)

func TestMeasureNativeOpenVPNExitSpeedUnmanaged(t *testing.T) {
	e := NewEngine(t.TempDir())
	raw := e.MeasureNativeOpenVPNExitSpeed("jp-not-managed")
	var got struct {
		OK      bool   `json:"ok"`
		Managed bool   `json:"managed"`
		Bps     int64  `json:"bps"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("返回不是合法 JSON：%v / %s", err, raw)
	}
	if got.OK || got.Managed || got.Bps != 0 {
		t.Fatalf("预热组外的节点必须返回 managed=false 供 App 回退：%s", raw)
	}
}

func TestNativeExitProxyMapping(t *testing.T) {
	b := &warpBackend{}
	b.setNativeExitNodeIDs([]string{"jp-a", "jp-b", "jp-c"})
	name, ok := b.nativeExitProxyName("jp-a")
	if !ok || name != subout.OpenVPNEgressName {
		t.Fatalf("首选节点应映射到 %s：%s %v", subout.OpenVPNEgressName, name, ok)
	}
	name, ok = b.nativeExitProxyName("jp-c")
	if !ok || name != subout.NativeEgressAltName(2) {
		t.Fatalf("第三个节点应映射到 %s：%s %v", subout.NativeEgressAltName(2), name, ok)
	}
	if _, ok = b.nativeExitProxyName("kr-x"); ok {
		t.Fatal("不在预热组的节点必须返回 managed=false 供 App 回退")
	}
	b.clearNativeExitNodeIDs()
	if _, ok = b.nativeExitProxyName("jp-a"); ok {
		t.Fatal("清理后不应再映射到预热组")
	}
}

// 0.2.236：锁住「已连接后每 5 分钟后台测速并在满足条件时走现有重建流程」的接线。
// 策略的数值和确认逻辑由 app/src/test/.../AutoSpeedSwitchPolicyTest.java 行为测试覆盖；
// 这里防止只写策略却没有接到服务，或把跨国家/固定节点放开。
func TestAutoSpeedWatchWiring(t *testing.T) {
	svc, err := readAppFile("WarpVpnService.kt")
	if err != nil {
		t.Fatalf("读 WarpVpnService.kt 失败: %v", err)
	}
	for _, want := range []string{
		"delay(AutoSpeedSwitchPolicy.CHECK_INTERVAL_MS)",
		"ensureAutoSpeedWatch(generation)",
		"EngineBridge.nativeOpenVPNExitNodeIds(this)",
		"EngineBridge.measureNativeOpenVPNExitSpeed(this, candidate.id)",
		"val currentBps = measureExitBps()",
		"if (!current.cc.equals(selected, ignoreCase = true))",
		"n.id in nativeGroup",
		"n.cc.equals(selected, ignoreCase = true)",
		"classRankOf(n) <= classRankOf(current)",
		"intent?.getStringExtra(EXTRA_PREFER_NODE)",
		"EXTRA_AUTO_SPEED_SWITCH",
		"var preferId: String? = preferNodeId.takeIf { it.isNotEmpty() }",
		"fastSwitchDone = autoSpeedSwitch,",
		"scheduleAutoSpeedSwitch(",
		"使用现有重建流程切到",
		"if (autoSpeedProbeActive)",
		"autoSpeedSwitchJob?.isActive == true",
		// 0.2.240：连接后的测速决策移到可取消后台协程，并在计费网络上跳过。
		"startPostConnectSpeedAssess(",
		"postConnectSpeedJob?.cancel()",
		"isMeteredNetwork()",
	} {
		if !strings.Contains(svc, want) {
			t.Fatalf("WarpVpnService.kt 缺少 0.2.236 自动换点接线：%s", want)
		}
	}
	// 固定节点/未选国家/非 OpenVPN/订阅/代理：后台任务起点就必须拒绝启动，不能静默跨区。
	if !strings.Contains(svc, "private fun autoSpeedAllowed(s: AppSettings): Boolean") ||
		!strings.Contains(svc, "s.openvpn && !s.isSubscription && !s.isProxyMode") ||
		!strings.Contains(svc, "s.openvpnNodeId.isEmpty() && s.openvpnCountry.isNotEmpty()") ||
		!strings.Contains(svc, "if (!autoSpeedAllowed(initial)) return@launch") {
		t.Fatal("自动换点必须在固定节点、未选国家、非 OpenVPN/订阅/代理模式下禁用")
	}
	// 必须经过现有重建流程，而不是只改设置或直接切内核组。
	if !strings.Contains(svc, "runCatching { startConnect(intent) }") {
		t.Fatal("自动换点必须调用现有 startConnect 重建流程")
	}
	// 预热组里的候选走引擎直测，不能因为二次握手把在用的备选中继踢掉。
	if !strings.Contains(svc, "if (!native.managed || !native.ok || native.bps <= 0) {") {
		t.Fatal("已预热候选必须走原生出口直测分支")
	}
	if strings.Contains(svc, "EngineBridge.testOpenVpnNodes(this, listOf(candidate.id))") {
		t.Fatal("后台自动换点不应对当前预热组做二次握手探针")
	}

	policy, err := readAppFile("AutoSpeedSwitchPolicy.java")
	if err != nil {
		t.Fatalf("读 AutoSpeedSwitchPolicy.java 失败: %v", err)
	}
	for _, want := range []string{
		"CHECK_INTERVAL_MS = 5L * 60_000L",
		"SLOW_BPS = 200L * 1024L",
		"FASTER_RATIO = 2",
		"CONFIRMATIONS = 2",
		"候选不在所选国家，禁止跨区切换",
		"连续 2 次测速 ≥ 当前 2 倍",
	} {
		if !strings.Contains(policy, want) {
			t.Fatalf("AutoSpeedSwitchPolicy.java 缺少 0.2.236 策略片段：%s", want)
		}
	}
}

// 0.2.238：原生出口测速的 ctx 必须能被 CancelLongTask（Disconnect 会调它）取消。
func TestCancelLongTaskCancelsNativeExitSpeed(t *testing.T) {
	e := NewEngine(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.mu.Lock()
	e.speedCancel = cancel
	e.mu.Unlock()
	e.CancelLongTask()
	if ctx.Err() == nil {
		t.Fatal("CancelLongTask 必须取消原生出口测速")
	}
}

// 0.2.238：connecting 状态下重复 Connect 不应再产生「状态 connecting 不能转到 connecting」。
func TestConnectWhileConnectingIgnored(t *testing.T) {
	e := NewEngine(t.TempDir())
	if err := e.sess.transition(StateConnecting, nil); err != nil {
		t.Fatalf("准备 connecting 状态失败：%v", err)
	}
	if err := e.Connect("wg", "", false, false, 1280); err != nil {
		t.Fatalf("重复 Connect 不应返回错误：%v", err)
	}
	if got := e.sess.snapshot().State; got != StateConnecting {
		t.Fatalf("重复 Connect 后状态应保持 connecting，实际 %s", got)
	}
}

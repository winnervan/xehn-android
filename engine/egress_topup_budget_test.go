package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/warp"
)

// testTopUpNodes 构造一个节点池：2 个由 App 交来的 JP 节点、10 个 JP 池节点、
// 8 个 US 池节点。所有节点共用 sampleVPNGateOVPN（合法配置），ID 各不相同。
func testTopUpNodes() (pool []warp.VPNGateNode, provided []string) {
	provided = []string{"jp-pick-1", "jp-pick-2"}
	add := func(id, cc string) {
		pool = append(pool, warp.VPNGateNode{ID: id, CC: cc, Config: sampleVPNGateOVPN})
	}
	add("jp-pick-1", "JP")
	add("jp-pick-2", "JP")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("jp-pool-%02d", i), "JP")
	}
	for i := 0; i < 8; i++ {
		add(fmt.Sprintf("us-pool-%02d", i), "US")
	}
	return pool, provided
}

func testTopUpBackend(t *testing.T) *warpBackend {
	t.Helper()
	pool, provided := testTopUpNodes()
	b := &warpBackend{workDir: t.TempDir()}
	b.vpnGate = &warp.VPNGateCache{Nodes: pool}
	b.SetOpenVPNExit(true, provided, "JP家宽", "JP")
	return b
}

// WARP+OpenVPN：App 只交了 2 个候选，渲染时必须从节点池补满到 16，
// 且先同国（JP）、再跨区（US）。
func TestBuildWARPOpenVPNEgressTopsUpFromPoolTo16(t *testing.T) {
	b := testTopUpBackend(t)
	var mu sync.Mutex
	var lines []string
	report := func(s string) {
		mu.Lock()
		lines = append(lines, s)
		mu.Unlock()
	}
	cands, err := b.buildWARPOpenVPNEgress([]string{"jp-pick-1", "jp-pick-2"}, "", 1280, report)
	if err != nil {
		t.Fatalf("补满候选不应报错：%v", err)
	}
	want := 1 + nativeEgressAltCount
	if len(cands.NodeIDs) != want {
		t.Fatalf("应补满到 %d 个候选，实际 %d 个：%v", want, len(cands.NodeIDs), cands.NodeIDs)
	}
	if cands.NodeIDs[0] != "jp-pick-1" || cands.NodeIDs[1] != "jp-pick-2" {
		t.Fatalf("App 交来的候选必须保持最前：%v", cands.NodeIDs[:2])
	}
	for i := 2; i < 12; i++ {
		if !strings.HasPrefix(cands.NodeIDs[i], "jp-pool-") {
			t.Fatalf("第 %d 个应优先补同国 JP 池节点，实际 %s（%v）", i, cands.NodeIDs[i], cands.NodeIDs)
		}
	}
	for i := 12; i < want; i++ {
		if !strings.HasPrefix(cands.NodeIDs[i], "us-pool-") {
			t.Fatalf("同国不够后第 %d 个应跨区补 US 池节点，实际 %s", i, cands.NodeIDs[i])
		}
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "从节点池补入 14 个（同国 10，跨区 4）") {
		t.Fatalf("应打印补位数量与同国/跨区分布，实际日志：\n%s", joined)
	}
}

// 订阅模式 + OpenVPN 的候选构建走同一套节点池补满。
func TestBuildNativeOpenVPNEgressTopsUpFromPoolTo16(t *testing.T) {
	b := testTopUpBackend(t)
	cands, err := b.buildNativeOpenVPNEgress([]string{"jp-pick-1", "jp-pick-2"}, 1280, func(string) {})
	if err != nil {
		t.Fatalf("补满候选不应报错：%v", err)
	}
	want := 1 + nativeEgressAltCount
	if len(cands.NodeIDs) != want {
		t.Fatalf("应补满到 %d 个候选，实际 %d 个：%v", want, len(cands.NodeIDs), cands.NodeIDs)
	}
	for i := 2; i < 12; i++ {
		if !strings.HasPrefix(cands.NodeIDs[i], "jp-pool-") {
			t.Fatalf("订阅模式第 %d 个应优先补同国池节点，实际 %s", i, cands.NodeIDs[i])
		}
	}
	for i := 12; i < want; i++ {
		if !strings.HasPrefix(cands.NodeIDs[i], "us-pool-") {
			t.Fatalf("订阅模式同国不够后第 %d 个应跨区补位，实际 %s", i, cands.NodeIDs[i])
		}
	}
}

// 候选握手总预算必须是 8s，整轮连接失败预算 15s（验收：失败轮 ≤15s）。
func TestWarmupAndConnectBudgetsPinned(t *testing.T) {
	if nativeWarmupTotalBudget != 8*time.Second {
		t.Fatalf("候选握手总预算应为 8s，实际 %s", nativeWarmupTotalBudget)
	}
	if nativeWARPModeConnectBudget != 15*time.Second {
		t.Fatalf("WARP+OpenVPN 整轮预算应为 15s，实际 %s", nativeWARPModeConnectBudget)
	}
}

// 所有候选都握不上手时，候选握手必须在 ~8s 内返回预算错误，而不是等满
// 单个候选 20s 窗口（也不进入 mixed-port 串行复核继续烧时间）。
func TestCandidateWarmupTotalBudgetCapsAt8s(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 前置就绪探测立即失败，让 waitWarpBaseReady 每 500ms 轮询而不是卡住；
		// 出口握手（/proxies/openvpn-exit*/delay）挂住，直到 wctx 在 8s 取消。
		if strings.HasSuffix(r.URL.Path, "/proxies/warp-base/delay") {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		select {
		case <-r.Context().Done():
		case <-stop:
			w.WriteHeader(http.StatusGatewayTimeout)
		}
	}))
	defer func() {
		close(stop)
		srv.Close()
	}()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse httptest url: %v", err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host: %v", err)
	}
	apiPort, _ := strconv.Atoi(portStr)

	b := &warpBackend{}
	cands := &nativeEgressCandidates{NodeIDs: []string{
		"jp-1.1.1.1-1111",
		"jp-2.2.2.2-2222",
	}}
	var mu sync.Mutex
	var lines []string
	report := func(s string) {
		mu.Lock()
		lines = append(lines, s)
		mu.Unlock()
	}

	start := time.Now()
	verr := b.verifyNativeOpenVPNEgress(context.Background(), apiPort, 0, cands, nil, nil, report)
	elapsed := time.Since(start)

	if !errors.Is(verr, errCandidateWarmupBudget) {
		t.Fatalf("应返回候选握手总预算哨兵错误，实际：%v", verr)
	}
	if elapsed > nativeWarmupTotalBudget+1500*time.Millisecond {
		t.Fatalf("候选握手拖了 %s 才失败（总预算 %s）", elapsed, nativeWarmupTotalBudget)
	}
	mu.Lock()
	joined := strings.Join(lines, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "候选握手总预算 8s 用尽") {
		t.Fatalf("日志应明确说明预算用尽，实际：\n%s", joined)
	}
}

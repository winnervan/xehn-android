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

// WARP+OpenVPN：App 只交了 2 个候选，渲染时从节点池补满；锁定国家（JP）时
// **禁止跨区补位**（0.2.239）—— 同国池只有 10 个 → 共 12 个候选。
func TestBuildWARPOpenVPNEgressTopsUpFromPoolWithinCountry(t *testing.T) {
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
	// 0.2.240：渲染槽位降到 8（1+7）→ 2 个交来的 + 6 个同国池节点。
	if len(cands.NodeIDs) != 8 {
		t.Fatalf("补满后应为 8 个候选（2 + 6），实际 %d 个：%v", len(cands.NodeIDs), cands.NodeIDs)
	}
	if cands.NodeIDs[0] != "jp-pick-1" || cands.NodeIDs[1] != "jp-pick-2" {
		t.Fatalf("App 交来的候选必须保持最前：%v", cands.NodeIDs[:2])
	}
	for i, id := range cands.NodeIDs {
		if strings.HasPrefix(id, "us-pool-") {
			t.Fatalf("锁定国家时不得跨区补位：第 %d 个是 %s", i, id)
		}
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "从节点池补入 6 个（同国 6，跨区 0）") {
		t.Fatalf("应打印补位数量与同国/跨区分布，实际日志：\n%s", joined)
	}
}

// 订阅模式 + OpenVPN 的候选构建走同一套节点池补满；锁定国家同样不得跨区。
func TestBuildNativeOpenVPNEgressTopsUpFromPoolWithinCountry(t *testing.T) {
	b := testTopUpBackend(t)
	cands, err := b.buildNativeOpenVPNEgress([]string{"jp-pick-1", "jp-pick-2"}, 1280, func(string) {})
	if err != nil {
		t.Fatalf("补满候选不应报错：%v", err)
	}
	if len(cands.NodeIDs) != 8 {
		t.Fatalf("补满后应为 8 个候选（2 + 6），实际 %d 个：%v", len(cands.NodeIDs), cands.NodeIDs)
	}
	for i := 2; i < 8; i++ {
		if !strings.HasPrefix(cands.NodeIDs[i], "jp-pool-") {
			t.Fatalf("订阅模式第 %d 个应补同国池节点，实际 %s", i, cands.NodeIDs[i])
		}
	}
}

// 0.2.239 预算口径：候选握手 13s、缓存命中整轮 15s、冷启动整轮 26s、
// 冷启动单端点握手 3.5s，候选握手并发 5 路。
func TestWarmupAndConnectBudgetsPinned(t *testing.T) {
	if nativeWarmupTotalBudget != 13*time.Second {
		t.Fatalf("候选握手总预算应为 13s，实际 %s", nativeWarmupTotalBudget)
	}
	if nativeWARPModeConnectBudget != 15*time.Second {
		t.Fatalf("缓存命中的整轮预算应保持 15s，实际 %s", nativeWARPModeConnectBudget)
	}
	if nativeWARPModeColdBudget != 26*time.Second {
		t.Fatalf("冷启动整轮预算应为 26s，实际 %s", nativeWARPModeColdBudget)
	}
	if nativeWARPHandshakeTimeoutCold != 3500*time.Millisecond {
		t.Fatalf("冷启动单端点握手应为 3.5s，实际 %s", nativeWARPHandshakeTimeoutCold)
	}
	if nativeWarmupConcurrency != 5 {
		t.Fatalf("候选握手并发应为 5 路，实际 %d", nativeWarmupConcurrency)
	}
}

// 所有候选都握不上手时，候选握手必须在 ~13s 内返回预算错误，而不是等满
// 单个候选 20s 窗口（也不进入 mixed-port 串行复核继续烧时间）。
func TestCandidateWarmupTotalBudgetCapsAt13s(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 前置就绪探测立即失败，让 waitWarpBaseReady 每 150ms 轮询而不是卡住；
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
	// 8 个候选、并发上限 5：预算到点时 0 失败 → 只发射了 5 路。
	// 0.2.251：摘要里的「已并行 N 路」必须是实际发射数（5），不能写候选总数（8）。
	cands := &nativeEgressCandidates{NodeIDs: []string{
		"jp-1.1.1.1-1111",
		"jp-2.2.2.2-2222",
		"jp-3.3.3.3-3333",
		"jp-4.4.4.4-4444",
		"jp-5.5.5.5-5555",
		"jp-6.6.6.6-6666",
		"jp-7.7.7.7-7777",
		"jp-8.8.8.8-8888",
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
	if !strings.Contains(joined, "候选握手总预算 13s 用尽") {
		t.Fatalf("日志应明确说明预算用尽，实际：\n%s", joined)
	}
	if !strings.Contains(joined, "本轮候选 8 个") {
		t.Fatalf("摘要应写本轮候选 8 个，实际：\n%s", joined)
	}
	if !strings.Contains(joined, "已并行 5 路") {
		t.Fatalf("摘要的「已并行」应为实际发射数 5（不是候选总数 8），实际：\n%s", joined)
	}
}

package engine

// 0.2.230：候选出口「第一个握手成功且出口校验过的直接用」。
//
// 需求原文：「候选预热并行：最多 8 个候选同时握手，第一个握手成功且出口校验过的
// 直接用，不等其余候选测速排名；测速改连接后后台做，只记录不阻塞」。
//
// 这里用一个假的内核控制器（httptest）跑真实的 verifyNativeOpenVPNEgress：
//   - 首选 openvpn-exit：探测 504（握手不成功）
//   - openvpn-exit~1：150ms 后探测成功（「握手成功」）
//   - openvpn-exit~2：要等 2.5s 才成功，而且延迟数字「更小」（= 排名会选它）
//
// 断言三件事：① 返回快（<1.5s）—— 没有等 ~2 那个候选、也没有做测速排名；
// ② 选中的是 ~1，出口组只切了一次；③ 两个阶段各有一行毫秒耗时日志。

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNativeEgressTakesFirstWarmRelayWithoutWaitingForOthers(t *testing.T) {
	var (
		mu       sync.Mutex
		switched []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/delay"):
			name, _ := url.PathUnescape(strings.TrimSuffix(strings.TrimPrefix(p, "/proxies/"), "/delay"))
			switch name {
			case "warp-base":
				_ = json.NewEncoder(w).Encode(map[string]int{"delay": 5})
			case "openvpn-exit":
				// 首选：探到了、没转发（握手不成功）
				w.WriteHeader(http.StatusGatewayTimeout)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "Timeout"})
			case "openvpn-exit~1":
				time.Sleep(150 * time.Millisecond)
				_ = json.NewEncoder(w).Encode(map[string]int{"delay": 123})
			case "openvpn-exit~2":
				// 「更快」的候选：慢得多才成功 —— 旧逻辑会等它参与排名。
				time.Sleep(2500 * time.Millisecond)
				_ = json.NewEncoder(w).Encode(map[string]int{"delay": 50})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case strings.HasPrefix(p, "/proxies/"):
			body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
			var payload struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(body, &payload)
			mu.Lock()
			switched = append(switched, payload.Name)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse httptest url: %v", err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host: %v", err)
	}
	apiPort, _ := strconv.Atoi(portStr)

	cands := &nativeEgressCandidates{NodeIDs: []string{
		"jp-1.1.1.1-1111",
		"jp-2.2.2.2-2222",
		"jp-3.3.3.3-3333",
	}}
	b := &warpBackend{}
	var (
		lineMu sync.Mutex
		lines  []string
	)
	report := func(s string) {
		lineMu.Lock()
		lines = append(lines, s)
		lineMu.Unlock()
	}

	start := time.Now()
	verr := b.verifyNativeOpenVPNEgress(context.Background(), apiPort, 0, cands, nil, nil, report)
	elapsed := time.Since(start)
	if verr != nil {
		t.Fatalf("第一个候选通过后应当直接连上，实际报错：%v", verr)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("花了 %s 才返回：还在等其余候选或做测速排名（要求「直接用」）", elapsed)
	}

	b.mu.Lock()
	gotNode := b.subExitNodeID
	b.mu.Unlock()
	if gotNode != "jp-2.2.2.2-2222" {
		t.Fatalf("胜出者应是第一个握手成功并通过出口校验的 jp-2.2.2.2-2222，实际 %q", gotNode)
	}

	mu.Lock()
	gotSwitch := append([]string(nil), switched...)
	mu.Unlock()
	if len(gotSwitch) != 1 || gotSwitch[0] != "openvpn-exit~1" {
		t.Fatalf("出口组只应切一次、切到 openvpn-exit~1，实际 %v", gotSwitch)
	}

	lineMu.Lock()
	text := strings.Join(lines, "\n")
	lineMu.Unlock()
	for _, want := range []string{"[耗时] 候选握手 ", "[耗时] 出口校验 ", "jp-2.2.2.2-2222"} {
		if !strings.Contains(text, want) {
			t.Fatalf("缺少 %q，日志：\n%s", want, text)
		}
	}
}

// 0.2.239：渲染槽位仍是 16 个候选，但同时握手的并发上限改为 5 路（滑动窗口）。
func TestNativeEgressParallelSlotsAreSixteen(t *testing.T) {
	if got := 1 + nativeEgressAltCount; got != 16 {
		t.Fatalf("候选槽位 = %d，应为 16（0.2.232）", got)
	}
	if nativeWarmupConcurrency != 5 {
		t.Fatalf("并发上限 = %d，应为 5 路（0.2.239）", nativeWarmupConcurrency)
	}
}

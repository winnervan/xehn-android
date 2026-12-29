package warp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 注册失败要重试三次（每次失败都上报一次），三次都失败才返回错误。
func TestRegisterRetryAttemptsThreeTimes(t *testing.T) {
	calls := 0
	var reports []string
	_, err := registerWithRetry(context.Background(), time.Second, func(s string) {
		reports = append(reports, s)
	}, func(_ context.Context, _ *http.Client) (int, error) {
		calls++
		return 0, errors.New("注册接口超时")
	})
	if !errors.Is(err, ErrRegistration) {
		t.Fatalf("三次失败后应返回终止换节点的注册错误: %v", err)
	}
	if calls != 3 {
		t.Fatalf("应重试 3 次，实际调用 %d 次", calls)
	}
	if len(reports) != 2 {
		t.Fatalf("应在前两次失败后各记一行重试日志，实际 %v", reports)
	}
}

// 前两次失败、第三次成功：整体算成功，不再多试。
func TestRegisterRetrySucceedsOnThirdAttempt(t *testing.T) {
	calls := 0
	got, err := registerWithRetry(context.Background(), time.Second, nil, func(_ context.Context, _ *http.Client) (string, error) {
		calls++
		if calls < 3 {
			return "", errors.New("临时失败")
		}
		return "account-ok", nil
	})
	if err != nil || got != "account-ok" {
		t.Fatalf("第三次应成功，实际 got=%q err=%v", got, err)
	}
	if calls != 3 {
		t.Fatalf("应在第 3 次成功，实际调用 %d 次", calls)
	}
}

// 用户断开（ctx 取消）立即停止重试，不再等后面两次。
func TestRegisterRetryStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err := registerWithRetry(ctx, time.Second, nil, func(_ context.Context, _ *http.Client) (int, error) {
		calls++
		cancel()
		return 0, errors.New("canceled")
	})
	if err == nil {
		t.Fatalf("取消后应返回错误")
	}
	if calls != 1 {
		t.Fatalf("取消后不该继续重试，实际调用 %d 次", calls)
	}
}

// 「注册请求走已通的代理」：设了代理，注册 client 就真的经它出去。
func TestRegisterClientUsesEstablishedProxy(t *testing.T) {
	SetRegisterProxy("socks5://127.0.0.1:1080")
	t.Cleanup(func() { SetRegisterProxy("") })

	c := registerClient(time.Second)
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatalf("注册 client 应带代理")
	}
	req, _ := http.NewRequest("GET", "https://api.cloudflareclient.com/", nil)
	u, err := tr.Proxy(req)
	if err != nil || u == nil || u.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("代理地址不对：u=%v err=%v", u, err)
	}

	SetRegisterProxy("")
	c2 := registerClient(time.Second)
	if tr2 := c2.Transport.(*http.Transport); tr2.Proxy != nil {
		t.Fatalf("没有已通代理时应直连，实际 Proxy 非空")
	}
}

// 注册超时/被墙：旧的本地账号文件必须原样保留（不删、不覆盖），并继续用它。
func TestRegistrationFailureKeepsStaleAccountFile(t *testing.T) {
	SetRegisterProxy("http://127.0.0.1:1")
	t.Cleanup(func() { SetRegisterProxy("") })

	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")
	old := account{
		ID: "old-id", Token: "old-token",
		PrivateKey: "b2xkLXByaXZhdGUta2V5", PeerPublicKey: "b2xkLXBlZXIta2V5",
		IPv4: "172.16.0.2", IPv6: "2606:4700:110:8a36::2",
	}
	if err := saveAccount(path, old); err != nil {
		t.Fatalf("准备旧账号失败：%v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读旧账号失败：%v", err)
	}
	// 让缓存超过有效期，逼它去注册（然后注册失败）。
	stale := time.Now().Add(-15 * 24 * time.Hour)
	if err := os.Chtimes(path, stale, stale); err != nil {
		t.Fatalf("改旧账号时间失败：%v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	raw, err := LoadOrRegisterAccount(ctx, path, "", nil)
	if err != nil {
		t.Fatalf("注册失败但有旧凭据时应沿用旧账号，不该报错：%v", err)
	}
	if !strings.Contains(raw, "old-id") || !strings.Contains(raw, "b2xkLXByaXZhdGUta2V5") {
		t.Fatalf("应返回旧账号凭据，实际 %s", raw)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("注册失败后旧账号文件被删掉了：%v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("注册失败不该改写旧账号文件\n之前: %s\n之后: %s", before, after)
	}
}

// 用户验收：注册失败重试总预算 10 秒，超了直接用旧凭据继续。
// 用一个「只收 CONNECT、从不回应」的本地代理模拟注册被墙/超时，实际走
// LoadOrRegisterAccount 全流程：必须在 ~10s 内返回旧账号，而不是 3×15s。
func TestRegistrationBudgetFallsBackToStaleWithinTenSeconds(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	defer func() {
		close(stop)
		srv.Close()
	}()
	SetRegisterProxy(srv.URL)
	t.Cleanup(func() { SetRegisterProxy("") })

	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")
	old := account{
		ID: "old-id", Token: "old-token",
		PrivateKey: "b2xkLXByaXZhdGUta2V5", PeerPublicKey: "b2xkLXBlZXIta2V5",
	}
	if err := saveAccount(path, old); err != nil {
		t.Fatalf("准备旧账号失败：%v", err)
	}
	stale := time.Now().Add(-15 * 24 * time.Hour)
	if err := os.Chtimes(path, stale, stale); err != nil {
		t.Fatalf("改旧账号时间失败：%v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	raw, err := LoadOrRegisterAccount(ctx, path, "", nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("注册预算用尽后应回退旧账号，不该报错：%v", err)
	}
	if !strings.Contains(raw, "old-id") {
		t.Fatalf("应返回旧账号凭据，实际 %s", raw)
	}
	if elapsed > registerTotalBudget+2*time.Second {
		t.Fatalf("注册失败后拖了 %s 才回退旧账号（总预算 %s）", elapsed, registerTotalBudget)
	}
}

// 用户要求：注册失败重试总预算封顶 10 秒（不许拖到 40 秒）。
func TestRegisterRetryTotalBudgetIsTenSeconds(t *testing.T) {
	if registerTotalBudget != 10*time.Second {
		t.Fatalf("注册重试总预算应为 10s，实际 %s", registerTotalBudget)
	}
}

// 总预算到点立即收手：即使单次 client 超时远大于预算，总耗时也不得
// 超过预算（+ 调度余量），并返回带「总预算」字样的错误让上层回退旧凭据。
func TestRegisterRetryBudgetStopsWithinTotal(t *testing.T) {
	const budget = 150 * time.Millisecond
	start := time.Now()
	calls := 0
	_, err := registerWithRetryBudget(context.Background(), budget, 5*time.Second, nil,
		func(ctx context.Context, c *http.Client) (int, error) {
			calls++
			// 模拟一次用光本次分到的超时的失败请求；每轮 client 超时必须
			// 被剩余预算摊短，而不是直接拿 5s 去睡。
			if c.Timeout > budget {
				t.Errorf("单次 client 超时 %s 未被总预算约束", c.Timeout)
			}
			// 尝试级 ctx 也必须带 deadline（一次尝试里可能有多个 HTTP 请求，
			// 必须靠 ctx 才能保证尝试整体不超分到的时间）。
			dl, ok := ctx.Deadline()
			if !ok {
				t.Fatalf("尝试 ctx 没有 deadline")
			}
			if time.Until(dl) > budget {
				t.Errorf("尝试 ctx 的 deadline 超出总预算：%s", time.Until(dl))
			}
			time.Sleep(c.Timeout)
			return 0, errors.New("注册接口超时")
		})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("预算用尽应返回错误")
	}
	if !strings.Contains(err.Error(), "总预算") {
		t.Fatalf("错误里应说明总预算用尽，实际：%v", err)
	}
	if calls < 1 || calls > registerAttempts {
		t.Fatalf("尝试次数应在 1..%d，实际 %d", registerAttempts, calls)
	}
	if elapsed > budget+350*time.Millisecond {
		t.Fatalf("总预算 %s 已过，却拖了 %s 才返回", budget, elapsed)
	}
}

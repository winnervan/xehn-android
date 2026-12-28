package warp

import (
	"context"
	"errors"
	"net/http"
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
	}, func(c *http.Client) (int, error) {
		calls++
		return 0, errors.New("注册接口超时")
	})
	if err == nil {
		t.Fatalf("三次都失败应返回错误")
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
	got, err := registerWithRetry(context.Background(), time.Second, nil, func(c *http.Client) (string, error) {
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
	_, err := registerWithRetry(ctx, time.Second, nil, func(c *http.Client) (int, error) {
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

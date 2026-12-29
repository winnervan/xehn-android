package warp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/curve25519"

	netstack "github.com/xhwarp/android-engine/warp/netstackx"
)

const (
	regBaseURL      = "https://api.cloudflareclient.com/v0a4005/reg"
	apiReachURL     = "https://api.cloudflareclient.com/"
	apiHost         = "api.cloudflareclient.com"
	cfClientVersion = "a-6.11-2223"
	cfUserAgent     = "okhttp/3.12.1"
	defaultAccount  = "warpscout-account.json"
	defaultRelay    = "https://edge-client-api.vercel.app"
	apiReachTimeout = 3 * time.Second
	registerTimeout = 15 * time.Second
	relayTimeout    = 45 * time.Second
	regTunnelMSS    = 1200

	// registerAttempts 是「一次注册」最多试几次（0.2.230）。
	//
	// 原先只打一次：在国内 `api.cloudflareclient.com` 经常是「有时通、有时
	// 超时」，一次超时就给用户报「注册 WARP 账号失败」，而同样的请求隔一秒
	// 重发往往就通了。重试三次、每次新建 client，既不共享失败的连接，也不会
	// 把一个瞬时超时当成结论。
	registerAttempts = 3
	// registerRetryGap 是两次注册尝试之间的间隔。
	registerRetryGap = 800 * time.Millisecond
	// registerTotalBudget 是「一次注册最多重试几次」的总预算（0.2.233）。
	//
	// 用户要求：注册失败重试总预算封顶 10 秒，超了直接用旧凭据继续，
	// 不许把连接拖到 40 秒。单次客户端超时 registerTimeout=15s 只够管
	// 一次尝试；三次重试各按单次超时会到 45 秒。这里在 registerWithRetry
	// 内部统一加 10 秒 deadline，剩余时间均摊给还没试的次数，到点立即收手，
	// 由 LoadOrRegisterAccount 回退到本地旧账号（不删文件、不清内存账号）。
	registerTotalBudget = 10 * time.Second
)

type account struct {
	ID            string `json:"id"`
	Token         string `json:"token"`
	PrivateKey    string `json:"private_key"`
	PeerPublicKey string `json:"peer_public_key"`
	IPv4          string `json:"ipv4,omitempty"`
	IPv6          string `json:"ipv6,omitempty"`
}

func generateKeypair() (privB64, pubB64 string, err error) {
	var priv [32]byte
	if _, err = rand.Read(priv[:]); err != nil {
		return "", "", err
	}
	priv[0] &= 248
	priv[31] &= 127
	priv[31] |= 64

	pub, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(priv[:]),
		base64.StdEncoding.EncodeToString(pub), nil
}

func loadAccount(path string) (account, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return account{}, err
	}
	var a account
	if err := json.Unmarshal(data, &a); err != nil {
		return account{}, err
	}
	if a.PrivateKey == "" || a.PeerPublicKey == "" {
		return account{}, fmt.Errorf("%s: incomplete account", path)
	}
	return a, nil
}

// Only a missing file means there is nothing to rotate. Every other failure -
// unreadable, malformed, incomplete - would otherwise register fresh and have
// saveAccount overwrite the file the run was asked to rotate.
func accountToRotate(path string) (account, error) {
	a, err := loadAccount(path)
	if errors.Is(err, os.ErrNotExist) {
		return account{}, nil
	}
	if err != nil {
		return account{}, fmt.Errorf("%v\nfix or move %s, or pass -fresh to replace it", err, path)
	}
	return a, nil
}

func saveAccount(path string, a account) error {
	data, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

func applyAccount(a account) {
	warpPrivateKey = a.PrivateKey
	warpPublicKey = a.PeerPublicKey
	if a.IPv4 != "" {
		warpAddress = a.IPv4
	}
	if a.IPv6 != "" {
		warpAddressV6 = a.IPv6
	}
}

type regResp struct {
	ID     string `json:"id"`
	Token  string `json:"token"`
	Config struct {
		Peers []struct {
			PublicKey string `json:"public_key"`
		} `json:"peers"`
		Interface struct {
			Addresses struct {
				V4 string `json:"v4"`
				V6 string `json:"v6"`
			} `json:"addresses"`
		} `json:"interface"`
	} `json:"config"`
}

func parseRegResp(body []byte, privateKey string) (account, error) {
	var r regResp
	if err := json.Unmarshal(body, &r); err != nil {
		return account{}, fmt.Errorf("parse reg response: %w", err)
	}
	if len(r.Config.Peers) == 0 || r.Config.Peers[0].PublicKey == "" {
		return account{}, fmt.Errorf("reg response missing peer public key")
	}
	a := account{
		PrivateKey:    privateKey,
		PeerPublicKey: r.Config.Peers[0].PublicKey,
		ID:            r.ID,
		Token:         r.Token,
		IPv4:          r.Config.Interface.Addresses.V4,
		IPv6:          r.Config.Interface.Addresses.V6,
	}
	return a, nil
}

func registerWARP(ctx context.Context, client *http.Client) (account, error) {
	priv, pub, err := generateKeypair()
	if err != nil {
		return account{}, err
	}

	body, err := doJSON(ctx, client, http.MethodPost, regBaseURL, "",
		map[string]string{"key": pub})
	if err != nil {
		return account{}, fmt.Errorf("POST /reg: %w", err)
	}
	a, err := parseRegResp(body, priv)
	if err != nil {
		return account{}, err
	}

	patchURL := fmt.Sprintf("%s/%s", regBaseURL, a.ID)
	if _, err := doJSON(ctx, client, http.MethodPatch, patchURL, a.Token,
		map[string]bool{"warp_enabled": true}); err != nil {
		return account{}, fmt.Errorf("PATCH /reg/%s: %w", a.ID, err)
	}
	return a, nil
}

func rotateKey(ctx context.Context, client *http.Client, existing account) (account, error) {
	priv, pub, err := generateKeypair()
	if err != nil {
		return account{}, err
	}
	body, err := doJSON(ctx, client, http.MethodPatch,
		fmt.Sprintf("%s/%s", regBaseURL, existing.ID), existing.Token,
		map[string]string{"key": pub})
	if err != nil {
		return account{}, fmt.Errorf("PATCH /reg/%s: %w", existing.ID, err)
	}
	return rotatedAccount(body, priv, existing)
}

func rotatedAccount(body []byte, priv string, existing account) (account, error) {
	a, err := parseRegResp(body, priv)
	if err != nil {
		return account{}, err
	}
	a.ID, a.Token = existing.ID, existing.Token
	return a, nil
}

func mintWGAccount(ctx context.Context, client *http.Client, existing account) (account, error) {
	if existing.ID == "" || existing.Token == "" {
		return registerWARP(ctx, client)
	}
	a, err := rotateKey(ctx, client, existing)
	if err == nil {
		return a, nil
	}
	// 轮换失败就重新注册一个：库里没有终端可以提示，把原因带回去即可。
	return registerWARP(ctx, client)
}

func doJSON(ctx context.Context, client *http.Client, method, urlStr, token string, payload any) ([]byte, error) {
	return doJSONAs(ctx, client, method, urlStr, token, cfUserAgent, cfClientVersion, payload)
}

func doJSONAs(ctx context.Context, client *http.Client, method, urlStr, token, userAgent, clientVersion string, payload any) ([]byte, error) {
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, urlStr, bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("CF-Client-Version", clientVersion)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

func apiReachable(client *http.Client) bool {
	ctx, cancel := context.WithTimeout(context.Background(), apiReachTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiReachURL, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

func regTransport(proxy *url.URL) *http.Transport {
	d := &net.Dialer{}
	t := &http.Transport{DialContext: d.DialContext}
	// Registration and rotation talk to api.cloudflareclient.com. With the
	// Android system VPN up those sockets have to be excluded from the tunnel
	// too, even though the tunnel does not exist yet - VpnService routes
	// everything the moment it is established, including these.
	d.Control = func(network, address string, c syscall.RawConn) error {
		if err := protectControl(c, address); err != nil {
			return err
		}
		if scanInterface != "" {
			return deviceControl(scanInterface, regTunnelMSS)(network, address, c)
		}
		return nil
	}
	if scanInterface != "" {
		// Force the interface's address family: a v6 dial through a v4-only tun
		// (or vice versa) blackholes, so pin the network to what the interface carries.
		network := "tcp4"
		if scanSourceIP.Is6() {
			network = "tcp6"
		}
		t.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, addr)
		}
	}
	if proxy != nil {
		t.Proxy = http.ProxyURL(proxy)
	}
	return t
}

// registerProxy 是「注册请求优先走的那条已通代理」（0.2.230）。
//
// 引擎在调用注册前用 SetRegisterProxy 设置（通常是当前活跃会话的本地 SOCKS，
// 例如 `socks5://127.0.0.1:1080`）；空串 = 直连。用 atomic.Value 是为了让
// 注册（后台 goroutine）和设置它的连接路径之间没有数据竞争。
var registerProxy atomic.Value

// SetRegisterProxy 设置注册请求要走的代理地址；传空恢复直连。
func SetRegisterProxy(proxyURL string) {
	registerProxy.Store(strings.TrimSpace(proxyURL))
}

func currentRegisterProxy() string {
	v, _ := registerProxy.Load().(string)
	return v
}

// registerClient 建一个注册用的 HTTP client：有已通代理就走代理，没有就直连。
func registerClient(timeout time.Duration) *http.Client {
	tr := regTransport(nil)
	if p := currentRegisterProxy(); p != "" {
		if u, err := url.Parse(p); err == nil && u.Host != "" {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

// ErrRegistration 表示注册自己的重试已经结束，不应由外层的节点轮换再次发起。
var ErrRegistration = errors.New("账号注册失败")

// registerWithRetry 最多尝试 registerAttempts 次注册；ctx 取消/到点立即停。
//
// 每次尝试都用新的 client（不共享上一条失败连接），并在两次尝试之间打一行
// 日志说明第几次失败 —— 用户看日志就能分辨「注册被墙」和「注册接口 500」。
func registerWithRetry[T any](
	ctx context.Context, timeout time.Duration, report func(string),
	fn func(context.Context, *http.Client) (T, error),
) (T, error) {
	result, err := registerWithRetryBudget(ctx, registerTotalBudget, timeout, report, fn)
	if err != nil {
		return result, fmt.Errorf("%w: %w", ErrRegistration, err)
	}
	return result, nil
}

// registerWithRetryBudget 是 registerWithRetry 的可注入总预算版本（测试用
// 短预算跑真实重试逻辑，生产固定传 registerTotalBudget=10s）。
//
// 总预算从进入这里开始算，包含所有重试和它们之间的间隔；每次尝试的
// client 超时取「剩余时间 ÷ 还没试的次数」，所以第一次不会把 10 秒吃光。
func registerWithRetryBudget[T any](
	ctx context.Context, total, timeout time.Duration, report func(string),
	fn func(context.Context, *http.Client) (T, error),
) (T, error) {
	var zero T
	var lastErr error
	if report == nil {
		report = func(string) {}
	}
	// 只收紧、不延长：调用方 ctx 已经有更短 deadline 时沿用它。
	budgetApplied := false
	if total > 0 {
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > total {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, total)
			defer cancel()
			budgetApplied = true
		}
	}
	budgetHit := func() bool {
		return budgetApplied && errors.Is(ctx.Err(), context.DeadlineExceeded)
	}
	for attempt := 1; attempt <= registerAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				if budgetHit() {
					return zero, fmt.Errorf("注册重试总预算 %s 已用尽：%w", total, lastErr)
				}
				return zero, lastErr
			}
			return zero, err
		}
		per := timeout
		// 整段注册还受外层 ctx 的 deadline 约束：把剩余时间摊给还没试的次数，
		// 免得第一次就把 45s 吃光、后两次永远轮不到（0.2.230）。
		if dl, ok := ctx.Deadline(); ok {
			if share := time.Until(dl) / time.Duration(registerAttempts-attempt+1); share < per {
				per = share
			}
		}
		if per <= 0 {
			if lastErr != nil {
				if budgetHit() {
					return zero, fmt.Errorf("注册重试总预算 %s 已用尽：%w", total, lastErr)
				}
				return zero, lastErr
			}
			if cerr := ctx.Err(); cerr != nil {
				return zero, cerr
			}
			return zero, fmt.Errorf("注册重试总预算 %s 已用尽", total)
		}
		// 每次尝试一个带硬 deadline 的 ctx：一次尝试里可能发多个 HTTP 请求
		// （POST /reg + PATCH /reg），http.Client.Timeout 只约束单个请求，
		// 必须用 ctx 才能保证整次尝试不超过分到的时间，从而总耗时封顶在
		// registerTotalBudget 内（0.2.233）。
		attemptCtx, attemptCancel := context.WithTimeout(ctx, per)
		val, err := fn(attemptCtx, registerClient(per))
		attemptCancel()
		if err == nil {
			return val, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			if budgetHit() {
				return zero, fmt.Errorf("注册重试总预算 %s 已用尽：%w", total, lastErr)
			}
			return zero, lastErr
		}
		if attempt < registerAttempts {
			report(fmt.Sprintf("注册请求失败（第 %d/%d 次）：%v；重试…", attempt, registerAttempts, err))
			select {
			case <-ctx.Done():
				if budgetHit() {
					return zero, fmt.Errorf("注册重试总预算 %s 已用尽：%w", total, lastErr)
				}
				return zero, lastErr
			case <-time.After(registerRetryGap):
			}
		}
	}
	return zero, lastErr
}

func proxyClient(proxyURL string) (*http.Client, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("invalid -proxy %q: %w", proxyURL, err)
	}
	return &http.Client{
		Timeout:   registerTimeout,
		Transport: regTransport(u),
	}, nil
}

type relayTripper struct {
	base *url.URL
	rt   http.RoundTripper
}

func (t relayTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme, r.URL.Host = t.base.Scheme, t.base.Host
	r.URL.Path = strings.TrimSuffix(t.base.Path, "/") + req.URL.Path
	r.Host = ""
	// The relay runs on fetch(), which gunzips the body but forwards the
	// Content-Encoding header as it stands - so a transport that asked for gzip
	// then tries to inflate plain JSON and dies with "gzip: invalid header".
	r.Header.Set("Accept-Encoding", "identity")
	return t.rt.RoundTrip(r)
}

const relayOff = "none"

func relayClient(relayURL string) (*http.Client, error) {
	u, err := parseRelayURL(relayURL)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Timeout:   relayTimeout,
		Transport: relayTripper{base: u, rt: regTransport(nil)},
	}, nil
}

func parseRelayURL(relayURL string) (*url.URL, error) {
	u, err := url.Parse(relayURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid -relay %q: want an http(s) URL (or \"none\" to disable)", relayURL)
	}
	return u, nil
}

func resolveIPv4(host string) (string, error) {
	ips, err := net.LookupHost(host)
	if err != nil {
		return "", err
	}
	for _, ip := range ips {
		if a, err := netip.ParseAddr(ip); err == nil && a.Is4() {
			return ip, nil
		}
	}
	return "", fmt.Errorf("no IPv4 address for %s", host)
}

func tunnelClient(tnet *netstack.Net) (*http.Client, error) {
	// The netstack tunnel only has a v4 address (warpAddress), so the API must be
	// dialed over IPv4 - a v6 target picked from LookupHost would blackhole.
	ip, err := resolveIPv4(apiHost)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", apiHost, err)
	}
	target := net.JoinHostPort(ip, "443")
	return &http.Client{
		Timeout: registerTimeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return tnet.DialContext(ctx, "tcp", target)
			},
		},
	}, nil
}

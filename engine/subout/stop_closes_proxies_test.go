package subout

import (
	"io"
	"sync/atomic"
	"testing"
	"time"
)

type fakeProxyCloser struct {
	calls   atomic.Int32
	block   <-chan struct{}
	started chan<- struct{}
}

func (f *fakeProxyCloser) Close() error {
	f.calls.Add(1)
	if f.started != nil {
		select {
		case f.started <- struct{}{}:
		default:
		}
	}
	if f.block != nil {
		<-f.block
	}
	return nil
}

func withProxyClosers(t *testing.T, fn func() []io.Closer, wait time.Duration) {
	t.Helper()
	oldFn, oldWait := currentProxiesFn, proxyCloseWait
	currentProxiesFn = fn
	proxyCloseWait = wait
	t.Cleanup(func() {
		currentProxiesFn = oldFn
		proxyCloseWait = oldWait
		mu.Lock()
		running = false
		hasApplied = false
		mu.Unlock()
	})
}

func TestStopClosesOldProxiesAndIsIdempotent(t *testing.T) {
	f1, f2 := &fakeProxyCloser{}, &fakeProxyCloser{}
	withProxyClosers(t, func() []io.Closer { return []io.Closer{f1, f2} }, time.Second)
	mu.Lock()
	running = true
	hasApplied = true
	mu.Unlock()

	Stop()
	if got := f1.calls.Load(); got != 1 {
		t.Fatalf("旧 proxy 1 的 Close 应被调用 1 次，实际 %d", got)
	}
	if got := f2.calls.Load(); got != 1 {
		t.Fatalf("旧 proxy 2 的 Close 应被调用 1 次，实际 %d", got)
	}
	if Running() {
		t.Fatal("Stop 后 running 仍为 true")
	}

	// 重复 Stop 必须幂等：不 panic、不再关第二次。
	Stop()
	if got := f1.calls.Load(); got != 1 {
		t.Fatalf("重复 Stop 又关了一次旧 proxy 1（%d 次）", got)
	}
}

func TestStopBeforeCapsBlockedClose(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	f := &fakeProxyCloser{block: block}
	withProxyClosers(t, func() []io.Closer { return []io.Closer{f} }, 2*time.Second)
	mu.Lock()
	running = true
	mu.Unlock()
	start := time.Now()
	StopBefore(start.Add(150 * time.Millisecond))
	if elapsed := time.Since(start); elapsed > time.Second || f.calls.Load() != 1 || Running() {
		t.Fatalf("退出没有按余量关闭旧出站: %v, calls=%d", elapsed, f.calls.Load())
	}
}

func TestStopHoldsLockWhileClosingProxies(t *testing.T) {
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	f := &fakeProxyCloser{block: block, started: started}
	withProxyClosers(t, func() []io.Closer { return []io.Closer{f} }, 5*time.Second)
	mu.Lock()
	running = true
	mu.Unlock()

	done := make(chan struct{})
	go func() {
		Stop()
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("Stop 没有开始关闭旧出站")
	}

	// Stop 在关闭旧出站期间必须持有 mu（Start/ApplyConfig 要互斥）。
	locked := make(chan struct{})
	go func() {
		mu.Lock()
		mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
		t.Fatal("Stop 在关闭旧出站时没有持有锁：ApplyConfig 可能与 Stop 竞态")
	case <-time.After(100 * time.Millisecond):
	}

	close(block)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("释放旧出站后 Stop 卡死")
	}
	select {
	case <-locked:
	case <-time.After(time.Second):
		t.Fatal("Stop 结束后锁没有释放")
	}
}

func TestCloseProxiesBoundedTimesOut(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	f := &fakeProxyCloser{block: block}
	start := time.Now()
	n := closeProxiesBounded([]io.Closer{f}, 50*time.Millisecond)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("有界等待失效：耗时 %v", elapsed)
	}
	if n != 0 {
		t.Fatalf("阻塞中的 Close 不应计入完成数，实际 %d", n)
	}
}

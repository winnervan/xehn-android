package engine

// 心跳端口这一类的硬门禁用例（0.2.177）。
//
// 这一版修的是「假失败」：换端点会重建 mihomo，端口每次都变，而心跳 goroutine
// 是带端口起来的，没人更新它。真机 0.2.176 的原文：
//
//	[tunnel] [mihomo] RESTful API listening at: 127.0.0.1:42059
//	[tunnel] [front] 前置心跳 5 失败：控制器请求失败: … 127.0.0.1:41667 …
//	                 dial tcp 127.0.0.1:41667: connect: connection refused（连续 1 次）
//	[engine] 连接失败: 前置交接后数据面不通：第 1 次探测超时且前置心跳也不通
//	[diag]   连接结束（成功=false） … 耗时=59.7s
//
// 也就是说：**我们敲错门，判成了「链路坏」**。下面三条用例守的就是这件事。

import (
	"errors"
	"strings"
	"testing"
)

// TestFrontControllerDownDetectsRefused 守「端口失效」的识别词。
//
// 认不出来 = 又会被读成「前置不通」，所以按真机原句逐字钉住。
func TestFrontControllerDownDetectsRefused(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		err  error
		want bool
	}{
		{
			name: "真机 0.2.176 原句",
			msg: `控制器请求失败: Get "http://127.0.0.1:41667/proxies/warp-base/delay?` +
				`expected=200-499&timeout=2500&url=https%3A%2F%2F1.1.1.1%2Fcdn-cgi%2Ftrace": ` +
				`dial tcp 127.0.0.1:41667: connect: connection refused`,
			want: true,
		},
		{name: "内核换实例时控制器被关", msg: "控制器请求失败: http: Server closed", want: true},
		{name: "错误对象里带 refused", err: errors.New("dial tcp 127.0.0.1:41667: connect: connection refused"), want: true},
		{name: "真的超时（前置不通）", msg: "Timeout", want: false},
		{name: "拿到了延迟（前置通）", msg: "", want: false},
		{name: "别的错误", msg: "proxy not found", want: false},
	}
	for _, c := range cases {
		if got := frontControllerDown(c.msg, c.err); got != c.want {
			t.Errorf("%s：判成 %v，应为 %v（%q）", c.name, got, c.want, c.msg)
		}
	}
}

// TestFrontWatchPortFollowsKernel 守「端口每换一颗内核就更新」。
func TestFrontWatchPortFollowsKernel(t *testing.T) {
	w := newFrontWatch(func(string) {})
	if got := w.currentAPIPort(); got != 0 {
		t.Fatalf("没设置过时端口应为 0，得到 %d", got)
	}
	w.setAPIPort(41667)
	if got := w.currentAPIPort(); got != 41667 {
		t.Fatalf("端口 = %d，想要 41667", got)
	}
	w.setAPIPort(42059) // 换端点重来 → 新内核
	if got := w.currentAPIPort(); got != 42059 {
		t.Fatalf("换内核后端口 = %d，想要 42059", got)
	}
	// nil 安全：调用点里 fw 可能是 nil（只读旁证不该成为崩溃源）。
	var nilWatch *frontWatch
	nilWatch.setAPIPort(1)
	if got := nilWatch.currentAPIPort(); got != 0 {
		t.Fatalf("nil frontWatch 应返回 0，得到 %d", got)
	}
}

// TestFrontWatchPortDownNotCounted 守「控制器不可达不计入心跳成败」。
//
// 混进去的后果很具体：小结会写「心跳 4/6 通」，读的人以为前置有两次不通，
// 于是下一版去打链路 —— 其实那两次只是敲错了门。
func TestFrontWatchPortDownNotCounted(t *testing.T) {
	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })

	w.note(170, "", nil)                      // 一次真心跳
	w.notePortDown("connection refused", nil) // 一次敲错门
	w.notePortDown("http: Server closed", nil)

	sum := w.summary()
	if !strings.Contains(sum, "心跳 1/1 通") {
		t.Fatalf("端口失效被算进成败了：%s", sum)
	}
	if !strings.Contains(sum, "2 次没问到") {
		t.Fatalf("小结没写出「没问到」的次数：%s", sum)
	}
	if len(lines) != 3 {
		t.Fatalf("应打 3 行（1 次心跳 + 2 次未取到），实际 %d 行：%v", len(lines), lines)
	}
	for _, l := range lines[1:] {
		if !strings.Contains(l, "不计入心跳成败") {
			t.Fatalf("未取到的行必须写明不计入：%s", l)
		}
	}
}

// TestFrontWatchPortFailLeavesStreakAlone 守「敲错门不许把连续失败刷上去」。
//
// worst 会被 0.2.169 的 laggy 判据和用户读的「最长连续失败」用到：
// 让端口失效把它刷到 3，日志就会说「前置连续失败 3 次」，全是假的。
func TestFrontWatchPortFailLeavesStreakAlone(t *testing.T) {
	w := newFrontWatch(func(string) {})
	w.note(170, "", nil)
	w.notePortDown("connection refused", nil)
	w.notePortDown("connection refused", nil)
	w.notePortDown("connection refused", nil)
	if w.worst != 0 {
		t.Fatalf("连续失败被端口失效刷成了 %d，应该是 0", w.worst)
	}
	if w.ok != 1 || w.fail != 0 {
		t.Fatalf("ok/fail = %d/%d，应为 1/0", w.ok, w.fail)
	}
}

// TestFrontControllerDownHeartbeatNotCounted 守 0.2.220：后台心跳也必须先问
// frontControllerDown。
//
// 真机 0.2.219（第 899 行 KR 失败轮）的原文：
//
//	[tunnel] [mihomo] RESTful API listening at: 127.0.0.1:36883   ← 新内核
//	[tunnel] [front] 前置心跳 5 失败：控制器请求失败: … 127.0.0.1:35673 …
//	                 connect: connection refused（连续 1 次）
//	[tunnel] [front] 前置小结：心跳 4/5 通（最长连续失败 1 次）
//
// 0.2.177 把这一档从 probeNow 里清掉了，但后台心跳走的是 note() 直记，
// 又把它读成「前置不通」。这里守两件事：refused 只进 portFail，不进 ok/fail；
// 真的 Timeout 仍要记失败（不许把真故障一起抹平）。
func TestFrontControllerDownHeartbeatNotCounted(t *testing.T) {
	var lines []string
	w := newFrontWatch(func(s string) { lines = append(lines, s) })

	w.note(170, "", nil) // 旧端点上的成功心跳
	w.noteHeartbeat(
		`控制器请求失败: Get "http://127.0.0.1:35673/proxies/warp-base/delay?expected=200-499": `+
			`dial tcp 127.0.0.1:35673: connect: connection refused`, 0, nil)
	w.noteHeartbeat("Timeout", 0, nil) // 真不通，照旧记失败

	if w.ok != 1 || w.fail != 1 || w.worst != 1 {
		t.Fatalf("ok/fail/worst = %d/%d/%d，应为 1/1/1（超时算连续 1 次）", w.ok, w.fail, w.worst)
	}
	if w.portFail != 1 {
		t.Fatalf("portFail = %d，应为 1", w.portFail)
	}
	sum := w.summary()
	if !strings.Contains(sum, "心跳 1/2 通") {
		t.Fatalf("端口失效被算进成败了：%s", sum)
	}
	if !strings.Contains(sum, "1 次没问到") {
		t.Fatalf("小结没写出「没问到」的次数：%s", sum)
	}
	if len(lines) != 3 {
		t.Fatalf("应打 3 行（1 成功 + 1 未取到 + 1 超时），实际 %d 行：%v", len(lines), lines)
	}
	if !strings.Contains(lines[1], "不计入心跳成败") {
		t.Fatalf("未取到的行必须写明不计入：%s", lines[1])
	}
	if !strings.Contains(lines[2], "Timeout") {
		t.Fatalf("真超时必须仍记为失败：%s", lines[2])
	}
}

// TestFrontControllerDownHeartbeatIsWired 守接线：startHeartbeat 必须走
// noteHeartbeat，而不是直接 note() —— 否则上面的函数本身再对也没用。
func TestFrontControllerDownHeartbeatIsWired(t *testing.T) {
	src := readEngineFile(t, "front_watch.go")
	i := strings.Index(src, "func (w *frontWatch) startHeartbeat")
	if i < 0 {
		t.Fatal("找不到 startHeartbeat：调用点被改名或删掉了")
	}
	j := strings.Index(src[i:], "func (w *frontWatch) noteHeartbeat")
	if j <= 0 {
		t.Fatal("找不到 noteHeartbeat：函数被改名或删掉了")
	}
	if !strings.Contains(src[i:i+j], "noteHeartbeat(") {
		t.Error("后台心跳还在直接 note()：端口失效又会被读成「前置不通」（0.2.219 第 845 行）")
	}
}

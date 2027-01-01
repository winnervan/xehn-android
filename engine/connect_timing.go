package engine

import (
	"context"
	"sync"
	"time"
)

// 连接阶段记账（0.2.233）。
//
// `[diag] 连接结束 … 耗时=…` 是整轮连接的总耗时；此前每段 `[耗时] …`
// 各自只覆盖自己那一段（WARP 试检 / 候选握手 / 出口校验），加起来永远和
// 总耗时对不上 —— 账号准备、tun 交给内核、前置交接探测、候选构建等时间
// 都没有归属。这里把整轮 connect 窗口切成互不重叠的阶段；连接结束时用
//
//	total - (账号准备 + tun 建立 + 前置交接 + 候选握手 + 出口校验)
//
// 得到「其余」，保证分项相加严格等于连接结束耗时（按毫秒）。
const (
	connectStageAccount = "账号准备"
	connectStageTun     = "tun 建立"
	// 0.2.242（审计 P1）：原「前置交接」拆成两段 —— warp.Dial（前置拨号）
	// 与交接后探测（前置探测），用来区分 ~850ms 花在握手还是探测上。
	connectStageDial   = "前置拨号"
	connectStageFront  = "前置探测"
	connectStageWarm   = "候选握手"
	connectStageVerify = "出口校验"
	connectStageOther  = "其余"
)

// connectStageOrder 是连接结束时打印分项的顺序（与用户约定的清单一致）。
var connectStageOrder = []string{
	connectStageAccount,
	connectStageTun,
	connectStageDial,
	connectStageFront,
	connectStageWarm,
	connectStageVerify,
}

type connectTimingKey struct{}

// connectTiming 是一轮 Connect 的阶段计时累加器。各阶段都在连接窗口内
// 串行发生、互不重叠；Add 仍加锁，避免以后有阶段从旁路 goroutine 记账时
// 触发数据竞争。
type connectTiming struct {
	mu     sync.Mutex
	stages map[string]time.Duration
}

func newConnectTiming() *connectTiming {
	return &connectTiming{stages: make(map[string]time.Duration)}
}

// withConnectTiming 把一块空账本挂到 ctx 上，供后端各连接路径按阶段记账。
func withConnectTiming(ctx context.Context) (context.Context, *connectTiming) {
	t := newConnectTiming()
	return context.WithValue(ctx, connectTimingKey{}, t), t
}

// connectTimingFrom 取当前连接账本；没有（例如测试或非 Connect 入口）返回 nil。
func connectTimingFrom(ctx context.Context) *connectTiming {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(connectTimingKey{}).(*connectTiming)
	return t
}

// add 累加一个阶段的耗时；nil 账本 / 非正耗时是空操作。
func (t *connectTiming) add(stage string, d time.Duration) {
	if t == nil || d <= 0 {
		return
	}
	t.mu.Lock()
	t.stages[stage] += d
	t.mu.Unlock()
}

// span 从调用时刻开始计时，返回的函数把耗时记到 stage（可重复调用只记一次
// 由调用方自行保证；这里每次调用都会累加）。
func (t *connectTiming) span(stage string) func() {
	start := time.Now()
	return func() { t.add(stage, time.Since(start)) }
}

// stageLine 是连接结束时分项日志的一行。
type stageLine struct {
	name string
	ms   int64
}

// lines 生成有序分项（含最后的「其余」）。每个值取整到毫秒，并保证
// 所有分项（含其余）相加严格等于参数 totalMS：
//   - 正常情况：其余 = totalMS - 已计阶段之和；
//   - 若某处计时意外重叠导致已计之和大于 totalMS，从最大项里扣掉多出的
//     毫秒数（宁可少报一段，也不能让账目出现负数或总和对不上）。
func (t *connectTiming) lines(totalMS int64) ([]stageLine, int64) {
	if totalMS < 0 {
		totalMS = 0
	}
	out := make([]stageLine, 0, len(connectStageOrder)+1)
	var sum int64
	for _, name := range connectStageOrder {
		var ms int64
		if t != nil {
			t.mu.Lock()
			ms = t.stages[name].Milliseconds()
			t.mu.Unlock()
		}
		if ms < 0 {
			ms = 0
		}
		out = append(out, stageLine{name: name, ms: ms})
		sum += ms
	}
	// 防御性裁剪：各阶段本应互不重叠，这条分支只在计时点接错时兜底。
	for sum > totalMS {
		idx := -1
		for i := range out {
			if out[i].ms > 0 && (idx < 0 || out[i].ms > out[idx].ms) {
				idx = i
			}
		}
		if idx < 0 {
			sum = totalMS
			break
		}
		cut := sum - totalMS
		if cut > out[idx].ms {
			cut = out[idx].ms
		}
		out[idx].ms -= cut
		sum -= cut
	}
	other := totalMS - sum
	out = append(out, stageLine{name: connectStageOther, ms: other})
	return out, sum + other
}

// activeConnectTiming 取当前正在跑的 connect 账本（供没有 ctx 的
// TunProvider 回调记账）。
func (e *Engine) activeConnectTiming() *connectTiming {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.connectTiming
}

// logConnectTiming 在连接结束时打印六项分项和合计。lines 返回的
// 「分项之和 + 其余」严格等于 elapsed 的毫秒数，日志里的合计与
// 「连接结束 … 耗时=」（同一 elapsed）可以直接对上。
func (e *Engine) logConnectTiming(timing *connectTiming, elapsed time.Duration) {
	lines, totalMS := timing.lines(elapsed.Milliseconds())
	for _, ln := range lines {
		e.sess.logf("[耗时] 分项 %s %dms", ln.name, ln.ms)
	}
	e.sess.logf("[耗时] 分项合计 %dms（= 连接结束耗时 %dms）", totalMS, elapsed.Milliseconds())
}

package engine

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 分项（含其余）必须严格加总到整轮连接耗时。
func TestConnectTimingLinesSumToTotal(t *testing.T) {
	tm := newConnectTiming()
	tm.add(connectStageAccount, 1200*time.Millisecond)
	tm.add(connectStageTun, 300*time.Millisecond)
	tm.add(connectStageFront, 2500*time.Millisecond)
	tm.add(connectStageWarm, 4000*time.Millisecond)
	tm.add(connectStageVerify, 1000*time.Millisecond)

	lines, total := tm.lines(10_000)
	if total != 10_000 {
		t.Fatalf("total=%d，期望 10000（其余应为 1000ms）", total)
	}
	if len(lines) != len(connectStageOrder)+1 {
		t.Fatalf("应输出 %d 项（五个阶段 + 其余），实际 %d 项", len(connectStageOrder)+1, len(lines))
	}
	var sum int64
	for _, ln := range lines {
		sum += ln.ms
	}
	if sum != 10_000 {
		t.Fatalf("分项之和 %d != 连接耗时 10000：%#v", sum, lines)
	}
	last := lines[len(lines)-1]
	if last.name != connectStageOther || last.ms != 1000 {
		t.Fatalf("最后一项应为「其余 1000ms」，实际 %#v", last)
	}
}

// 阶段计时意外重叠（已计之和 > total）也不能出现负数或总和对不上。
func TestConnectTimingClampsOverlapToTotal(t *testing.T) {
	tm := newConnectTiming()
	tm.add(connectStageFront, 150*time.Millisecond)
	tm.add(connectStageWarm, 100*time.Millisecond)

	lines, total := tm.lines(120)
	if total != 120 {
		t.Fatalf("total=%d，期望 120", total)
	}
	var sum int64
	for _, ln := range lines {
		if ln.ms < 0 {
			t.Fatalf("分项出现负数：%#v", ln)
		}
		sum += ln.ms
	}
	if sum != 120 {
		t.Fatalf("裁剪后分项之和 %d != 120：%#v", sum, lines)
	}
}

// 一轮完整 Connect（假后端）结束后，日志里六个分项齐全且合计等于
// 「连接结束 … 耗时=」的毫秒数。
type timedFakeBackend struct{}

func (timedFakeBackend) Connect(ctx context.Context, _ Request, _ func(string)) (Result, error) {
	tm := connectTimingFrom(ctx)
	if tm == nil {
		return Result{}, context.DeadlineExceeded
	}
	tm.add(connectStageAccount, time.Millisecond)
	time.Sleep(2 * time.Millisecond)
	tm.add(connectStageTun, time.Millisecond)
	tm.add(connectStageFront, time.Millisecond)
	tm.add(connectStageWarm, time.Millisecond)
	tm.add(connectStageVerify, time.Millisecond)
	return Result{ExitIP: "203.0.113.7", Country: "JP", Endpoint: "198.51.100.1:2408"}, nil
}

func (timedFakeBackend) Close() error { return nil }

func TestConnectEndLogsAllStageTotals(t *testing.T) {
	e := NewEngine(t.TempDir())
	e.setBackend(timedFakeBackend{})
	if err := e.Connect("wg", "", false, false, 1280); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if s := waitState(t, e, StateConnected, 2*time.Second); s.State != StateConnected {
		t.Fatalf("未进入 connected：%#v", s)
	}
	t.Cleanup(func() { _ = e.Disconnect() })

	logs := e.sess.logs()
	seen := map[string]int64{}
	for _, line := range strings.Split(logs, "\n") {
		const pfx = "[耗时] 分项 "
		if !strings.HasPrefix(line, pfx) {
			continue
		}
		rest := strings.TrimPrefix(line, pfx)
		i := strings.LastIndex(rest, " ")
		if i < 0 || !strings.HasSuffix(rest, "ms") {
			t.Fatalf("分项日志格式不对：%q", line)
		}
		name := rest[:i]
		ms, err := strconv.ParseInt(strings.TrimSuffix(rest[i+1:], "ms"), 10, 64)
		if err != nil {
			t.Fatalf("分项耗时解析失败 %q：%v", line, err)
		}
		seen[name] = ms
	}
	for _, name := range connectStageOrder {
		if _, ok := seen[name]; !ok {
			t.Errorf("日志缺少阶段 %q；日志：\n%s", name, logs)
		}
	}
	if _, ok := seen[connectStageOther]; !ok {
		t.Errorf("日志缺少「%s」；日志：\n%s", connectStageOther, logs)
	}

	re := regexp.MustCompile(`\[耗时\] 分项合计 (\d+)ms（= 连接结束耗时 (\d+)ms）`)
	m := re.FindStringSubmatch(logs)
	if m == nil {
		t.Fatalf("找不到分项合计日志；日志：\n%s", logs)
	}
	lineTotal, err1 := strconv.ParseInt(m[1], 10, 64)
	endTotal, err2 := strconv.ParseInt(m[2], 10, 64)
	if err1 != nil || err2 != nil {
		t.Fatalf("解析合计失败：%q", m[0])
	}
	if lineTotal != endTotal {
		t.Fatalf("分项合计 %dms != 连接结束耗时 %dms", lineTotal, endTotal)
	}
	var sum int64
	for _, ms := range seen {
		sum += ms
	}
	if sum != lineTotal {
		t.Fatalf("六项分项之和 %dms != 合计 %dms：%v", sum, lineTotal, seen)
	}
}

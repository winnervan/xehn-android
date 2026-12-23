package engine

import "testing"

func TestSelfcheckStillOnRejectsOldSessionGeneration(t *testing.T) {
	e := NewEngine(t.TempDir())
	e.setBackend(unwiredBackend{})
	// 模拟一次已连接会话（不经过真实连接）。
	if err := e.sess.transition(StateConnecting, func(s *Snapshot) {
		s.Proto, s.Endpoint = "awg", "8.6.112.1:2408"
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.sess.transition(StateConnected, nil); err != nil {
		t.Fatal(err)
	}
	gen1 := e.sess.connGeneration()
	if !e.selfcheckStillOn("8.6.112.1:2408", gen1) {
		t.Fatal("同一会话同一端点应允许自检出结论")
	}

	// 同端点原地复位（stopping -> idle -> connecting -> connected）：代数必须变。
	if err := e.sess.transition(StateStopping, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.sess.transition(StateIdle, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.sess.transition(StateConnecting, func(s *Snapshot) {
		s.Proto, s.Endpoint = "awg", "8.6.112.1:2408"
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.sess.transition(StateConnected, nil); err != nil {
		t.Fatal(err)
	}
	gen2 := e.sess.connGeneration()
	if gen2 == gen1 {
		t.Fatal("新的已连接会话必须拿到新的代数")
	}
	if e.selfcheckStillOn("8.6.112.1:2408", gen1) {
		t.Fatal("旧 selfcheck goroutine 不能在复位后的新会话里通过判断")
	}
	if !e.selfcheckStillOn("8.6.112.1:2408", gen2) {
		t.Fatal("新会话自己的自检应通过判断")
	}
}

package engine

import (
	"encoding/json"
	"strings"
	"testing"
)

// 0.2.197：App 靠这个字段把出口测速记给**真正在转发的中继**。
//
// 契约是 json 名为 `exitRelayNodeId`，且为空时从 JSON 里消失（omitempty）——
// Kotlin 侧用 optString("exitRelayNodeId", "") 取，两种形态都要安全。
func TestSnapshotExitRelayNodeIDJSON(t *testing.T) {
	var s Snapshot
	s.ExitRelayNodeID = "jp-133.32.1.84-1565"
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"exitRelayNodeId":"jp-133.32.1.84-1565"`) {
		t.Fatalf("字段名/值不对：%s", b)
	}
	// 空值必须不出现（omitempty），否则 App 会拿到 ""，与「没这个字段」语义相同
	// —— 但少一个字段能少一次 optString 的默认值歧义。
	var empty Snapshot
	eb, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	if strings.Contains(string(eb), "exitRelayNodeId") {
		t.Fatalf("空值不该出现在 JSON 里：%s", eb)
	}
}

// 非原生 OpenVPN 出口（Psiphon / 订阅 / 纯 WARP）不能报出一个「中继节点」：
// 那种连接没有 openvpn-exit 组，报出来会让 App 把读数记到毫不相干的节点上。
func TestExitRelayNodeIDOnlyForOpenVPN(t *testing.T) {
	b := &warpBackend{}
	b.subExitNodeID = "jp-1.2.3.4-1234"
	if got := b.exitRelayNodeID(); got != "" {
		t.Fatalf("没有 subEgressKind=openvpn 时不该返回值，得到 %q", got)
	}
	b.subEgressKind = "openvpn"
	if got := b.exitRelayNodeID(); got != "jp-1.2.3.4-1234" {
		t.Fatalf("openvpn 出口应返回节点 ID，得到 %q", got)
	}
	b.subEgressKind = "psiphon"
	if got := b.exitRelayNodeID(); got != "" {
		t.Fatalf("Psiphon 出口不该返回中继节点，得到 %q", got)
	}
}

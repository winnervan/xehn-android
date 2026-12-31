package engine

import (
	"context"
	"encoding/json"
	"net"
	"time"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

// MeasureNativeOpenVPNExitSpeed 测当前原生 OpenVPN 预热组里指定节点的实际吞吐（B/s）。
//
// 该节点必须已经由内核预热：直接经 mihomo 的 openvpn-exit / openvpn-exit~N
// 代理拨测速目标，不重新握手、不动当前在用的出口。节点不在当前预热组时
// 返回 managed=false，App 可回退到普通 testOpenVPNNodes 探针。
func (e *Engine) MeasureNativeOpenVPNExitSpeed(nodeID string) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return nativeExitSpeedJSON(false, false, 0, "引擎未安装")
	}
	proxyName, ok := wb.nativeExitProxyName(nodeID)
	if !ok {
		return nativeExitSpeedJSON(false, false, 0, "节点不在当前原生 OpenVPN 预热组")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// 0.2.238：登记 cancel，Disconnect / CancelLongTask 可以立刻掐断这 20 秒拨测。
	// 以前用 context.Background 的派生 ctx，断开后测速仍在跑，并且在「断开 → 关 tun」
	// 的收尾里继续对着已经关闭的内核出口写日志。
	e.mu.Lock()
	e.speedCancelGen++
	gen := e.speedCancelGen
	e.speedCancel = cancel
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		if e.speedCancelGen == gen {
			e.speedCancel = nil
		}
		e.mu.Unlock()
	}()
	warmup, window := warp.SelfcheckProbeWindows()
	open := func(ctx context.Context) (net.Conn, error) {
		return subout.DialProxy(ctx, proxyName, "speed.cloudflare.com", 443)
	}
	bps, why := warp.MeasureViaDialer(ctx, open, 4, warmup, window, 14*time.Second)
	if bps <= 0 {
		if why == "" {
			why = "测速没收到数据"
		}
		return nativeExitSpeedJSON(false, true, 0, why)
	}
	return nativeExitSpeedJSON(true, true, bps, "")
}

// NativeOpenVPNExitNodeIDs 返回当前原生 OpenVPN 预热组里的节点 ID 列表（按出口名顺序）。
// App 用它把后台自动换点的候选限制在同一个预热池里，避免对组外节点另起握手。
func (e *Engine) NativeOpenVPNExitNodeIDs() string {
	wb := e.warpBackendOf()
	var ids []string
	if wb != nil {
		ids = wb.nativeExitNodeIDsSnapshot()
	}
	if ids == nil {
		ids = []string{}
	}
	b, _ := json.Marshal(map[string]any{"ids": ids})
	return string(b)
}

func nativeExitSpeedJSON(ok, managed bool, bps int64, errMsg string) string {
	payload := map[string]any{
		"ok":      ok,
		"managed": managed,
		"bps":     bps,
	}
	if errMsg != "" {
		payload["error"] = errMsg
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

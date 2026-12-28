package engine

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/warp"
)

// 0.2.230：连接期的「按实测速度挑一条」（rankWarmedRelays）已删除 ——
// 现在第一个预热通过且出口校验过的候选直接用，测速挪到连接后后台只记录。
// 下面两条用例守的是**仍然存在**的两件事：后台量速的预算仍要覆盖探测各段；
// 引擎自己取消的量速不许记进中继的失败记忆。

// TestRelayRankBudgetCoversProbeStages 钉住 0.2.204 修的那个算术错误。
//
// 0.2.203 给的排行预算是 2.5s，而 warp 的量速函数固定 800ms 预热 + 2s 采样，
// 两段加起来就 2.8s —— 预算比它们还小，于是每条候选都在「预热刚结束、采样刚
// 开始」时被 deadline 掐掉。真机 0.2.203 第 3 轮原文（两条候选同一个死法）：
//
//	OpenVPN 出口：预热通过 2 条，按实测速度挑一条（每条量 2.5s，多花几秒）
//	OpenVPN 出口：候选 1/2 jp-219.104.134.176-26080 量不出速度（测速被取消），跳过
//	OpenVPN 出口：候选 2/2 jp-116.91.131.186-4528 量不出速度（测速被取消），跳过
//	并行预热全灭：改用 mixed-port 串行复核一次（delay 接口可能测不出这条链路）
//	mixed-port 复核通过：中继 jp-219.104.134.176-26080 其实在转发（delay 接口误判）
//
// 不但没挑成，两条健康中继还被记进失败记忆。这条用例保证预算永远大于
// 「预热 + 采样 + 建连余量」，同一类错误不会再出现。
func TestRelayRankBudgetCoversProbeStages(t *testing.T) {
	// 0.2.224：建连余量必须按 warp 真实的「拨号 + TLS」上限算（speedProbeConnectTO=5s），
	// 不能再按「出口已预热、约 200ms」拍脑袋 —— 4s 预算就是这么不够的。
	connectSlack := warp.SpeedProbeConnectTimeout()
	// ① 按本版用的调短参数算。
	need := nativeRelayRankWarmup + nativeRelayRankWindow + connectSlack
	// ② 再加一条更保守的下界：万一哪天又换回 warp 的通用默认
	//    （800ms 预热 + 2s 采样），预算也必须够，否则同样的 bug 会重演。
	if generic := 800*time.Millisecond + 2*time.Second + connectSlack; generic > need {
		need = generic
	}
	if nativeRelayRankBudget <= need {
		t.Fatalf("排行预算 %s 不够：预热 %s + 采样 %s + 建连上限 %s = %s，"+
			"预算必须严格大于它，否则慢候选会在 TLS 握手/预热阶段报「测速被取消」",
			nativeRelayRankBudget, nativeRelayRankWarmup, nativeRelayRankWindow,
			connectSlack, need)
	}
	if nativeRelayRankWarmup <= 0 || nativeRelayRankWindow <= 0 {
		t.Fatalf("预热/采样窗必须为正：%s / %s", nativeRelayRankWarmup, nativeRelayRankWindow)
	}
}

// TestRelayRankDoesNotBlameRelayForOwnCancel 钉住「引擎自己取消的量速不许记失败记忆」。
//
// 失败记忆会让节点在接下来 10 分钟排到后面、只给 8s 短预热窗 —— 把一条健康中继
// 判刑。而「测速被取消」只可能来自我们给的预算或上下文，跟中继无关。
func TestRelayRankDoesNotBlameRelayForOwnCancel(t *testing.T) {
	for _, why := range []string{
		"测速被取消",
		"测速被取消（budget 用尽）",
	} {
		if !relayRankSelfCancelled(why) {
			t.Fatalf("%q 应被认成「引擎自己取消」，不该记失败记忆", why)
		}
	}
	// 真的没数据必须照旧记失败：这是「握手成功但不转发」，要记住（0.2.160）。
	for _, why := range []string{
		"没有收到数据（EOF）",
		"首字节超时（等待 5s+2s）",
		"所有测速流都没拿到数据",
	} {
		if relayRankSelfCancelled(why) {
			t.Fatalf("%q 不该被认成自带取消：它说明这条中继确实没在转发", why)
		}
	}
}

// TestFrontSpeedFloorRejectsSawtoothEndpoints 钉住 0.2.206 提高的前置速度地板。
//
// 整条链的速度上限就是前置（出口中继跑在前置里面）。真机 0.2.205 日志（21:0x）
// 同一个端点池里测出过 2287 KB/s，可引擎接受了第一个「达标」的慢端点：
//
//	8.6.112.122:2408 上游实测 ≈416 KB/s，达标      ← 只比旧地板 400 KB/s 高一点
//	[selfcheck] egress=384KB/s tunnel=193KB/s verdict=forward_slow
//
// 这一条把「那些实测值必须低于地板、并把 2287 那种必须高于地板」钉下来 ——
// 否则下次有人把地板调回去，谁也不会注意到。
func TestFrontSpeedFloorRejectsSawtoothEndpoints(t *testing.T) {
	// 真机 0.2.205 里被当成「达标」接受、随后把整轮钉死的四个读数（KB/s）。
	for _, slow := range []int64{416, 515, 673, 728} {
		if got := slow * 1024; got >= nativeFrontMinSpeedBps {
			t.Fatalf("真机里的慢端点 %d KB/s 仍然 >= 地板 %d KB/s：它会被当成终点，"+
				"整轮被钉死在这个速度上", slow, nativeFrontMinSpeedBps/1024)
		}
	}
	// 同一个池子里确实测出过这些值，地板不能高到把它们也拒了。
	for _, fast := range []int64{880, 1284, 2287} {
		if got := fast * 1024; got < nativeFrontMinSpeedBps {
			t.Fatalf("好端点 %d KB/s 低于地板 %d KB/s：会白扫一遍再回退", fast, nativeFrontMinSpeedBps/1024)
		}
	}
	// 至少要比 1 个候选测得多余量；0 会让「挑最快的」永远走不到。
	if nativeFrontSpeedTries < 2 {
		t.Fatalf("nativeFrontSpeedTries=%d：少于 2 就没得比", nativeFrontSpeedTries)
	}
	// 提高地板是**安全的**，前提是 warp.Dial 保留「全都不达标就回退到最快那个」。
	// 没有那条回退，提高地板等于让用户连不上。
	src, err := readFileForTest("warp/session.go")
	if err != nil {
		t.Fatalf("读 warp/session.go 失败: %v", err)
	}
	if !strings.Contains(src, "没有端点达到") || !strings.Contains(src, "改用最快的") {
		t.Fatal("warp.Dial 的「全都不达标 → 回退到最快的那个」兜底不见了：" +
			"没有它，提高速度地板会让用户直接连不上")
	}
}

func readFileForTest(name string) (string, error) {
	b, err := os.ReadFile(name)
	return string(b), err
}

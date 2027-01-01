package engine

import (
	"os"
	"path/filepath"
	"testing"
)

// TestNativeObjectRulesBypassCN 钉住 0.2.246：原生（WARP+OpenVPN）内核要拿到
// 分流规则，否则 bypass-cn 只能由系统 VPN 侧数千次 excludeRoute 表达
// （0.2.245 三截日志：路由 89–180ms、建接口 413–922ms）。
//
// 行为断言：bypass-cn 下必须带 CN 网段与内置 CN 域名；其它策略不带 CN 名单。
func TestNativeObjectRulesBypassCN(t *testing.T) {
	b := &warpBackend{workDir: t.TempDir()}
	if err := os.WriteFile(b.cnRoutesPath(),
		[]byte("# sample\n1.2.0.0/16\n223.5.5.0/24\n"), 0o600); err != nil {
		t.Fatalf("写 cn-cidrs.txt: %v", err)
	}
	b.rulePolicy = "bypass-cn"
	b.ruleText = "direct,example.org"

	policy, text, cidrs, domains := b.nativeObjectRules()
	if policy != "bypass-cn" || text != "direct,example.org" {
		t.Fatalf("策略/规则文本没带出来：policy=%q text=%q", policy, text)
	}
	if len(cidrs) != 2 {
		t.Fatalf("bypass-cn 应带 2 条 CN 网段（注释行不算），实际 %d：%v", len(cidrs), cidrs)
	}
	if len(domains) == 0 {
		t.Fatal("bypass-cn 应带内置 CN 域名表（域名级分流），实际为空")
	}

	// 非 bypass-cn：只传用户规则，不加载 CN 名单。
	b.rulePolicy = "global"
	policy, text, cidrs, domains = b.nativeObjectRules()
	if policy != "global" || text != "direct,example.org" {
		t.Fatalf("global 策略应原样带出：policy=%q text=%q", policy, text)
	}
	if len(cidrs) != 0 || len(domains) != 0 {
		t.Fatalf("非 bypass-cn 不该带 CN 名单，实际 %d 个网段 / %d 个域名", len(cidrs), len(domains))
	}
}

// TestNativeObjectRulesNoCNFile 钉住「cn-cidrs.txt 还没落盘」的情形：策略照传，
// CN 名单为空（内核按 MATCH 走出口），不能因此报错或回退。
func TestNativeObjectRulesNoCNFile(t *testing.T) {
	b := &warpBackend{workDir: t.TempDir()}
	b.rulePolicy = "bypass-cn"
	policy, _, cidrs, domains := b.nativeObjectRules()
	if policy != "bypass-cn" {
		t.Fatalf("策略丢了：%q", policy)
	}
	if len(cidrs) != 0 {
		t.Fatalf("没有 cn-cidrs.txt 时不该凭空造网段：%v", cidrs)
	}
	if len(domains) == 0 {
		t.Fatal("内置 CN 域名表不依赖磁盘文件，应仍然带出")
	}
	if _, err := os.Stat(filepath.Join(b.workDir, "cn-cidrs.txt")); err == nil {
		t.Fatal("测试前提不成立：cn-cidrs.txt 不该存在")
	}
}

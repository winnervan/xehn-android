package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLogDegradeWiring 守 0.2.237 日志降级：
//   - 落盘前必须过 FileLogPolicy 白名单（四类：自动换节点 / 连接失败 /
//     账号重置 / 连接结束分项），正常测速与 DNS 明细不再写文件；
//   - 崩溃、退出/启动等 urgent 证据不受白名单限制；
//   - 自动换节点行经 EngineBridge.note → VpnLog.append 落盘，导出读的就是这个文件；
//   - CI 的 apk 任务运行 FileLogPolicyTest。
func TestLogDegradeWiring(t *testing.T) {
	vpnLog, err := readAppFile("VpnLog.kt")
	if err != nil {
		t.Fatalf("读 VpnLog.kt 失败: %v", err)
	}
	for _, want := range []string{
		"val persist = urgent || FileLogPolicy.keepInFile(line)",
		"val keep = persist || mustKeep(line)",
		"private fun writeLineLocked(ctx: Context, line: String, persist: Boolean)",
		"if (!persist) return",
		"writeLineLocked(ctx, line, persist)",
	} {
		if !strings.Contains(vpnLog, want) {
			t.Fatalf("VpnLog.kt 缺少 0.2.237 落盘白名单接线：%s", want)
		}
	}
	// 被过滤的 mihomo 明细汇总和限流汇总只镜像，不应重新写回文件。
	if !strings.Contains(vpnLog, "persist = false,") {
		t.Fatal("汇总行必须显式不落盘")
	}
	// urgent 通道仍要落盘：崩溃/退出标记靠它。
	if !strings.Contains(vpnLog, "VpnLog.appendUrgent(") {
		t.Fatal("启动/上次未正常结束标记必须走 urgent 落盘")
	}

	policy, err := readAppFile("FileLogPolicy.java")
	if err != nil {
		t.Fatalf("读 FileLogPolicy.java 失败: %v", err)
	}
	for _, want := range []string{
		"line.contains(\"自动换节点\")",
		"line.contains(\"账号已重置\")",
		"line.contains(\"连接失败\")",
		"line.contains(\"[耗时] 分项\")",
		"line.contains(\"连接结束\")",
		"line.contains(\"清理旧连接失败\")",
		"public static boolean keepInFile(String line)",
	} {
		if !strings.Contains(policy, want) {
			t.Fatalf("FileLogPolicy.java 缺少 0.2.237 白名单片段：%s", want)
		}
	}

	// 自动换节点行必须经 note() 走 VpnLog.append（跑白名单、进文件与 logcat）。
	svc, err := readAppFile("WarpVpnService.kt")
	if err != nil {
		t.Fatalf("读 WarpVpnService.kt 失败: %v", err)
	}
	if !strings.Contains(svc, "EngineBridge.note(\"[vpn] 自动换节点：$reason；") {
		t.Fatal("自动换节点行必须经 EngineBridge.note 写入")
	}
	eb, err := readAppFile("EngineBridge.kt")
	if err != nil {
		t.Fatalf("读 EngineBridge.kt 失败: %v", err)
	}
	if !strings.Contains(eb, "VpnLog.append(it, line)") {
		t.Fatal("note() 必须调用 VpnLog.append 落盘")
	}
	if !strings.Contains(eb, "VpnLog.readAll(it)") {
		t.Fatal("导出日志必须从 VpnLog 文件读全量")
	}

	ci, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("读 ci.yml 失败: %v", err)
	}
	for _, want := range []string{
		"FileLogPolicy.java",
		"FileLogPolicyTest.java",
		"com.xiaohe.vpn.FileLogPolicyTest",
	} {
		if !strings.Contains(string(ci), want) {
			t.Fatalf("ci.yml 缺少 FileLogPolicyTest 执行步骤：%s", want)
		}
	}
}

package subout

// 内核启动用例的进程隔离。
//
// mihomo 的 log.level 是包级全局变量：executor.ApplyConfig 与本包 Start 会写它，
// 而 mihomo 自己的 finalizer goroutine（autoCloseProxyAdapter.Close）和路由协程
// 会在任意时刻读它。这个第三方竞态在 -race 下表现为：
//
//	写 log.SetLevel ← subout.Start
//	读 log.print    ← autoCloseProxyAdapter.Close（GC finalizer）
//
// 只要同一进程里先后启动过两次内核，前一次配置的旧出站被 GC finalizer 关闭时
// 就可能正好撞上下一次 Start 写日志级别。用例本身不测并发，隔离只是让每个
// 内核启动用例独占一个进程：前面没有别的内核遗留的旧出站，finalizer 就不会在
// Start 写日志级别时并发读。覆盖率不减：三个用例仍在 -race 下执行，只是各自
// 一个进程。

import (
	"os"
	"os/exec"
	"testing"
)

var isolatedKernelTests = []string{
	"TestMihomoAcceptsNarrowHijack",
	"TestInternalResolverIgnoresFakeIP",
	"TestWARPBaseRendersKernelOutbound",
}

// skipWhenKernelTestsIsolated 由 TestMain 在父进程里设置的环境变量触发：
// 父进程只跑其余用例，内核启动用例已经在各自的子进程里跑过。
func skipWhenKernelTestsIsolated(t *testing.T) {
	if os.Getenv("SUB_KERNEL_CHILD") == "parent" {
		t.Skip("内核启动用例在独立进程中运行（mihomo 全局日志级别竞态）")
	}
}

func TestMain(m *testing.M) {
	// 子进程：只跑 -test.run 指定的那一个用例。
	if os.Getenv("SUB_KERNEL_CHILD") != "" {
		os.Exit(m.Run())
	}

	code := 0
	for _, name := range isolatedKernelTests {
		cmd := exec.Command(os.Args[0], "-test.v", "-test.count=1", "-test.run=^"+name+"$")
		cmd.Env = append(os.Environ(), "SUB_KERNEL_CHILD=1")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			code = 1
		}
	}

	// 本进程只跑其余用例；内核启动用例已在子进程里跑过。
	os.Setenv("SUB_KERNEL_CHILD", "parent")
	c := m.Run()
	if c != 0 {
		code = c
	}
	os.Exit(code)
}

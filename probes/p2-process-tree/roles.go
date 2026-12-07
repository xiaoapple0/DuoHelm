package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// runRole 在子进程里执行 P2_ROLE 指定的角色，返回进程退出码。
//
// 进程树：harness（测试主控）→ kernel（被测“内核”）→ plugin（“插件”）→ grandchild / stubborn / escaper（“孙进程”）。
// kernel 必须是独立进程：场景 2、3 要杀死它，同时 harness 还得活着检查残留。
func runRole(role string) int {
	dir := os.Getenv(envDir)
	if dir == "" {
		fmt.Fprintln(os.Stderr, "P2_DIR 未设置")
		return 2
	}
	switch role {
	case "kernel":
		return runKernel(dir)
	case "plugin":
		return runPlugin(dir)
	case "sleeper":
		return runSleeper(dir)
	case "stubborn":
		return runStubborn(dir)
	case "escaper":
		return runEscaper(dir)
	case "watchdog":
		return runWatchdog(dir)
	default:
		fmt.Fprintf(os.Stderr, "未知角色 %q\n", role)
		return 2
	}
}

// ---- kernel ----------------------------------------------------------------

// 停用序列的时间参数（探针内固定；M1.5 的 grace 由调用方传入）。
const (
	shutdownWait = 1000 * time.Millisecond // 等插件响应 Shutdown 并自行退出
	termGrace    = 500 * time.Millisecond  // POSIX：SIGTERM 之后到 SIGKILL 之前的宽限
)

func runKernel(dir string) int {
	mech, act, extra := os.Getenv(envMech), os.Getenv(envAct), os.Getenv(envExt)
	if err := writePID(dir, "kernel"); err != nil {
		return 2
	}
	recordKernelEnv(dir)
	t, err := startTree(dir, mech, extra)
	if err != nil {
		appendLine(dir, "kernel.result", "error=start-tree: "+err.Error())
		return 5
	}
	if !waitFile(dir, "plugin.ready", 10*time.Second) {
		appendLine(dir, "kernel.result", "error=plugin-not-ready")
		return 5
	}
	if mech == mechWatchdog {
		if err := waitPIDs(dir, []string{"watchdog"}, 5*time.Second); err != nil {
			appendLine(dir, "kernel.result", "error=watchdog-not-ready: "+err.Error())
			return 5 // fail-closed：watchdog 没就绪就不能报 kernel.ready，否则会把“没有保护”误测成“零残留”
		}
	}
	launchDaemon(dir, extra)
	appendLine(dir, "kernel.ready", "ok")
	// 门闩：等 harness 登记完全部 pid（Windows 上先打开进程句柄）并抓好进程快照，再执行动作；
	// 否则 panic / 强杀可能抢在登记之前，把“进程已不在”误判成“零残留”。
	if !waitFile(dir, "go", 20*time.Second) {
		appendLine(dir, "kernel.result", "error=no-go-signal")
		return 5
	}

	switch act {
	case actPanic:
		panic("p2 探针：模拟内核未捕获 panic")
	case actExit:
		os.Exit(1)
	case actDirectTerm:
		t.directTerm()
		time.Sleep(1000 * time.Millisecond)
		appendLine(dir, "kernel.direct-done", "ok")
		blockForever()
	case actDirectKill:
		t.directKill()
		time.Sleep(1000 * time.Millisecond)
		appendLine(dir, "kernel.direct-done", "ok")
		blockForever()
	case actWait:
		blockForever()
	case actGraceful:
		kernelGraceful(dir, t, extra)
		return 0
	case actDisarmObserve:
		kernelDisarmObserve(dir, t)
		return 0
	default:
		appendLine(dir, "kernel.result", "error=unknown-action "+act)
		return 2
	}
	return 0
}

func waitFile(dir, name string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// kernelGraceful 走一遍完整的停用序列：
// 1. 应用层 Shutdown（探针里用写 stdin 一行代替 gRPC Shutdown RPC；Windows 可改用 CTRL_BREAK_EVENT）；
// 2. 超时或插件退出后仍有残留成员，则整树强杀（POSIX：SIGTERM → 宽限 → SIGKILL 整个进程组；Windows：TerminateJobObject）；
// 3. 方案 A：先 disarm watchdog 并等它静默退出，再关闭管道。
func kernelGraceful(dir string, t *tree, extra string) {
	start := time.Now()
	t.requestShutdown(extra)
	exited := t.waitPluginExit(shutdownWait)
	appendLine(dir, "kernel.result", fmt.Sprintf("plugin_exited_within_shutdown_wait=%v", exited))
	stage := t.forceTree(termGrace)
	appendLine(dir, "kernel.result", "stage="+stage)
	appendLine(dir, "kernel.result", "disarm="+t.finish())
	appendLine(dir, "kernel.result", fmt.Sprintf("elapsed_ms=%d", time.Since(start).Milliseconds()))
}

// kernelDisarmObserve：进程组仍存活时先 disarm 并关闭管道，观察 watchdog 是否仍向该 pgid 发了信号。
func kernelDisarmObserve(dir string, t *tree) {
	appendLine(dir, "kernel.result", "disarm="+t.finish())
	time.Sleep(1500 * time.Millisecond)
	appendLine(dir, "kernel.result", fmt.Sprintf("group_alive_after_pipe_closed=%v", t.groupAlive()))
	appendLine(dir, "kernel.result", "stage="+t.forceTree(termGrace))
}

// ---- plugin ----------------------------------------------------------------

func runPlugin(dir string) int {
	mech, extra := os.Getenv(envMech), os.Getenv(envExt)
	if err := writePID(dir, "plugin"); err != nil {
		return 2
	}
	intr := make(chan os.Signal, 4)
	signal.Notify(intr, os.Interrupt)
	go func() {
		for s := range intr {
			appendLine(dir, "plugin.signals", s.String())
			if !hasExtra(extra, extraHangPlugin) {
				appendLine(dir, "plugin.graceful", "interrupt")
				os.Exit(0)
			}
		}
	}()

	self, err := os.Executable()
	if err != nil {
		return 2
	}
	names := []string{"grandchild", "stubborn"}
	spawn := func(role, name string) {
		c := exec.Command(self)
		c.Env = roleEnv(role, dir, envName+"="+name, envExt+"="+extra)
		if err := c.Start(); err != nil {
			appendLine(dir, "plugin.errors", "spawn "+role+": "+err.Error())
			return
		}
		go func() { _ = c.Wait() }() // 回收孙进程，避免插件进程里堆积僵尸
	}
	spawn("sleeper", "grandchild")
	spawn("stubborn", "stubborn")
	switch {
	case hasExtra(extra, extraEscapeSetsid):
		spawn("escaper", "escaper")
		names = append(names, "escaper")
	case hasExtra(extra, extraEscapeSetpgid):
		spawn("escaper", "escaper")
		names = append(names, "escaper")
	}
	if hasExtra(extra, extraWinEscape) {
		spawnWinEscapes(dir, self)
	}
	if err := waitPIDs(dir, names, 10*time.Second); err != nil {
		appendLine(dir, "plugin.errors", err.Error())
		return 5 // fail-closed：孙进程没起来就不能报 plugin.ready，否则“零残留”会是假 PASS
	}
	appendLine(dir, "plugin.ready", "ok")
	if hasExtra(extra, extraDeafPlugin) {
		blockForever() // 卡死的插件：既不响应 Shutdown，也看不到 stdin EOF
		return 0
	}

	// stdin 同时承载两件事：Shutdown 消息，以及（方案 B）父进程存活的“心跳”。
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) != "shutdown" {
			continue
		}
		if hasExtra(extra, extraHangPlugin) {
			continue // 模拟插件卡死、不响应 Shutdown
		}
		appendLine(dir, "plugin.graceful", "shutdown")
		return 0
	}
	// stdin EOF：父进程（内核）已经不在了。
	if mech == mechParentPipe {
		appendLine(dir, "plugin.parent-eof", "kill-own-group")
		killOwnGroup()
		return 0
	}
	blockForever() // 方案 A / 对照组：插件本身不做任何父进程监看
	return 0
}

// ---- grandchildren ---------------------------------------------------------

func runSleeper(dir string) int {
	_ = writePID(dir, os.Getenv(envName))
	blockForever()
	return 0
}

// runStubborn：忽略 SIGTERM / CTRL_BREAK（只记录收到），只有强杀才能结束它。
func runStubborn(dir string) int {
	c := make(chan os.Signal, 8)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	if hasExtra(os.Getenv(envExt), extraLogHup) {
		signal.Notify(c, syscall.SIGHUP)
	}
	_ = writePID(dir, "stubborn")
	for s := range c {
		appendLine(dir, "stubborn.signals", s.String())
	}
	return 0
}

// runEscaper：孙进程自行调用 setsid() / setpgid(0, 0) 脱离原进程组（POSIX 反例）。
func runEscaper(dir string) int {
	extra := os.Getenv(envExt)
	kind := "setsid"
	if hasExtra(extra, extraEscapeSetpgid) {
		kind = "setpgid"
	}
	info, err := escapeGroup(kind)
	if err != nil {
		appendLine(dir, "escaper.info", "error: "+err.Error())
		return 3
	}
	appendLine(dir, "escaper.info", info)
	_ = writePID(dir, "escaper")
	blockForever()
	return 0
}

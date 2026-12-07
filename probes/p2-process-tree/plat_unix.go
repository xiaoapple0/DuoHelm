//go:build linux || darwin

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// tree 是 kernel 角色持有的“受管进程树”：插件在独立进程组里（pgid == 插件 pid）。
type tree struct {
	dir, mech string
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	exited    chan struct{}
	pgid      int

	// 方案 A：watchdog 及其控制管道。写端只在内核手里，且是 O_CLOEXEC（os.Pipe 默认），不传给 watchdog 与插件。
	wd       *exec.Cmd
	wdW      *os.File
	wdExited chan struct{}
	wdCode   int
}

func startTree(dir, mech, extra string) (*tree, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	t := &tree{dir: dir, mech: mech, exited: make(chan struct{}), wdExited: make(chan struct{})}

	if mech == mechWatchdog {
		// 先起 watchdog（此时还不知道 pgid），插件起来后再经管道发 arm 消息。
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		wd := exec.Command(self)
		wd.Env = roleEnv("watchdog", dir)
		wd.ExtraFiles = []*os.File{r}                       // 子进程里是 fd 3，只有读端
		wd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // 独立会话 + 独立进程组：不会被对插件组的信号误伤
		if err := wd.Start(); err != nil {
			_ = r.Close()
			_ = w.Close()
			return nil, err
		}
		_ = r.Close() // 内核自己不需要读端
		t.wd, t.wdW = wd, w
		go func() {
			_ = wd.Wait()
			t.wdCode = wd.ProcessState.ExitCode()
			close(t.wdExited)
		}()
	}

	cmd, external := pluginCmd(self, dir, mech, extra)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // pgid == 插件 pid
	if hasExtra(extra, extraLeakWriteEnd) && t.wdW != nil {
		cmd.ExtraFiles = []*os.File{t.wdW} // 对照组：故意把写端泄漏给插件
	}
	fail := func(err error) (*tree, error) { // 失败路径：关闭控制管道写端，未武装的 watchdog 会静默退出（码 4），不留句柄与孤儿
		if t.wdW != nil {
			_ = t.wdW.Close()
		}
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fail(err)
	}
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	t.cmd, t.stdin, t.pgid = cmd, stdin, cmd.Process.Pid
	registerDirect(dir, external, t.pgid)
	go func() { _ = cmd.Wait(); close(t.exited) }()

	if t.wdW != nil {
		if _, err := fmt.Fprintf(t.wdW, "A%d\n", t.pgid); err != nil {
			return fail(fmt.Errorf("向 watchdog 发送 arm 失败：%w", err))
		}
	}
	return t, nil
}

func (t *tree) directTerm() { _ = syscall.Kill(t.cmd.Process.Pid, syscall.SIGTERM) }
func (t *tree) directKill() { _ = syscall.Kill(t.cmd.Process.Pid, syscall.SIGKILL) }

func (t *tree) requestShutdown(string) { _, _ = io.WriteString(t.stdin, "shutdown\n") }

func (t *tree) waitPluginExit(d time.Duration) bool {
	select {
	case <-t.exited:
		return true
	case <-time.After(d):
		return false
	}
}

// groupAlive：进程组里是否还有成员（含尚未被收养者回收的僵尸）。进程组非空期间 pgid 不会被复用。
func (t *tree) groupAlive() bool {
	err := syscall.Kill(-t.pgid, 0)
	return err == nil || err == syscall.EPERM
}

func (t *tree) waitGroupGone(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !t.groupAlive() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return !t.groupAlive()
}

// forceTree：进程组里还有成员就先 SIGTERM，宽限后仍有成员再 SIGKILL。
func (t *tree) forceTree(grace time.Duration) string {
	if !t.groupAlive() {
		return "none-needed"
	}
	_ = syscall.Kill(-t.pgid, syscall.SIGTERM)
	if t.waitGroupGone(grace) {
		return "sigterm"
	}
	_ = syscall.Kill(-t.pgid, syscall.SIGKILL)
	if t.waitGroupGone(2 * time.Second) {
		return "sigkill"
	}
	return "sigkill-failed"
}

// finish：方案 A 的“解除武装”——先发 disarm，等 watchdog 静默退出，再关闭管道。其他机制无事可做。
func (t *tree) finish() string {
	if t.wdW == nil {
		return "n/a"
	}
	if hasExtra(os.Getenv(envExt), extraSkipDisarm) {
		_ = t.wdW.Close() // 对照组：不 disarm 直接关管道
		select {
		case <-t.wdExited:
			return fmt.Sprintf("skipped exit=%d", t.wdCode)
		case <-time.After(2 * time.Second):
			return "skipped exit=timeout"
		}
	}
	if _, err := io.WriteString(t.wdW, "D\n"); err != nil {
		return "write-failed: " + err.Error()
	}
	var res string
	select {
	case <-t.wdExited:
		res = fmt.Sprintf("ok exit=%d", t.wdCode)
	case <-time.After(2 * time.Second):
		res = "timeout"
	}
	_ = t.wdW.Close()
	return res
}

// killOwnGroup 是方案 B 的“父管道 EOF → 清理”动作：插件向自己所在的进程组发 SIGKILL（包括自己）。
func killOwnGroup() {
	if pgid := syscall.Getpgrp(); validPID(pgid) {
		_ = sendSignal(-pgid, syscall.SIGKILL)
	}
}

// escapeGroup 让当前进程脱离原进程组：setsid()（新会话 + 新进程组）或 setpgid(0, 0)（仅新进程组）。
func escapeGroup(kind string) (string, error) {
	switch kind {
	case "setsid":
		if _, err := unix.Setsid(); err != nil {
			return "", err
		}
	case "setpgid":
		if err := unix.Setpgid(0, 0); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("未知脱离方式 %q", kind)
	}
	sid, _ := unix.Getsid(0)
	return fmt.Sprintf("kind=%s pid=%d pgid=%d sid=%d", kind, os.Getpid(), syscall.Getpgrp(), sid), nil
}

// ---- watchdog ----------------------------------------------------------------

// runWatchdog 是方案 A 的守望进程：fd 3 是控制管道读端。
// 协议（按行）：`A<pgid>` 武装；`D` 解除武装。
// 武装后遇到 EOF（内核被强杀或崩溃，写端被 OS 关闭）→ 向 -pgid 发 SIGKILL，退出码 3；
// 收到 `D` → 静默退出，退出码 0（不向任何进程组发信号）；未武装就遇到 EOF → 退出码 4。
func runWatchdog(dir string) int {
	_ = writePID(dir, "watchdog")
	f := os.NewFile(3, "p2-watchdog-ctl")
	if f == nil {
		return 2
	}
	rd := bufio.NewReader(f)
	pgid := 0
	for {
		line, err := rd.ReadString('\n')
		if err != nil { // EOF 或读错误：一律按“内核已不在”处理
			if pgid <= 1 {
				appendLine(dir, "watchdog.log", "eof-unarmed")
				return 4
			}
			appendLine(dir, "watchdog.log", fmt.Sprintf("fire pgid=%d", pgid))
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			return 3
		}
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "A"):
			v, perr := parseArm(line)
			if perr != nil {
				appendLine(dir, "watchdog.log", "bad-arm "+perr.Error())
				return 2
			}
			pgid = v
			appendLine(dir, "watchdog.log", fmt.Sprintf("armed pgid=%d", pgid))
		case line == "D":
			appendLine(dir, "watchdog.log", "disarmed")
			return 0
		}
	}
}

// parseArm 解析 `A<pgid>`。pgid ≤ 1 一律拒绝：kill(-1, SIGKILL) 会杀死所有可杀进程，kill(0) 是自己的组。
func parseArm(line string) (int, error) {
	v, err := strconv.Atoi(strings.TrimPrefix(line, "A"))
	if err != nil {
		return 0, err
	}
	if v <= 1 {
		return 0, fmt.Errorf("拒绝武装 pgid=%d", v)
	}
	return v, nil
}

// ---- harness 侧的进程引用 ----------------------------------------------------

type procRef struct{ pid int }

func openRef(pid int) (procRef, error) { return procRef{pid: pid}, nil }

// alive：进程存在且不是僵尸。僵尸（已退出、等待被回收）对“残留”判定应视为已退出。
func (r procRef) alive() bool {
	if !validPID(r.pid) {
		return false // pid 0 / 1 / 负数：kill(0, 0) 会“成功”，不能当成进程存活
	}
	err := syscall.Kill(r.pid, 0)
	if err != nil && err != syscall.EPERM {
		return false
	}
	return !isZombie(r.pid)
}

func (r procRef) kill()  { r.send(syscall.SIGKILL) }
func (r procRef) close() {}

// stop 向进程发 SIGSTOP（模拟插件卡死）。
func (r procRef) stop() { r.send(syscall.SIGSTOP) }

// sendSignal 是发信号的唯一出口，测试里可替换为记录器（对真实 pid 0 / -1 发 SIGKILL 会波及整个进程组乃至全部进程）。
var sendSignal = syscall.Kill

// send 只向有效 pid（> 1）发信号；其余一律不发。
func (r procRef) send(sig syscall.Signal) {
	if validPID(r.pid) {
		_ = sendSignal(r.pid, sig)
	}
}

func killProcess(p *os.Process) { _ = p.Kill() }

// ---- 与 Windows 对称的空实现 -------------------------------------------------

func recordKernelEnv(string)         {}
func launchDaemon(string, string)    {}
func spawnWinEscapes(string, string) {}

// ---- harness 侧：启动 kernel、进程快照 -----------------------------------------------

// outerJob 仅 Windows 场景 6 使用；POSIX 上是占位类型。
type outerJob struct{}

func (*outerJob) close() {}

func newOuterJob(bool, bool) (*outerJob, error) {
	return nil, fmt.Errorf("外层 Job 仅 Windows 有意义")
}

func startKernel(cmd *exec.Cmd, _ string, _ *outerJob) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // kernel 自成一组，不与 harness 同组
	return cmd.Start()
}

func harnessInJob() string { return "n/a" }

type procInfo struct {
	pid, ppid, pgid int
	name            string
}

// snapshotProcs 用 `ps` 取全部进程的 pid / ppid / pgid / 命令行（Linux 与 macOS 的 ps 都支持这组选项）。
func snapshotProcs() ([]procInfo, error) {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,command=").Output()
	if err != nil {
		return nil, err
	}
	var procs []procInfo
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		pgid, e3 := strconv.Atoi(f[2])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		procs = append(procs, procInfo{pid: pid, ppid: ppid, pgid: pgid, name: strings.Join(f[3:], " ")})
	}
	return procs, nil
}

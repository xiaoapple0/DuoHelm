//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ---- Job Object ---------------------------------------------------------------

// newJob 创建 Job，句柄不可继承（kernel 之外没有任何进程持有它，kernel 被杀时 OS 关闭句柄触发 KILL_ON_JOB_CLOSE）。
// limitFlags 里总是包含 KILL_ON_JOB_CLOSE；breakawayOK / silentBreakaway 仅用于对照组。
func newJob(breakawayOK, silentBreakaway bool) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	flags := uint32(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
	if breakawayOK {
		flags |= windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	}
	if silentBreakaway {
		flags |= windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = flags
	// x/sys/windows 以 uintptr 接收缓冲区地址，栈增长会让它指向旧栈，所以调用期间固定缓冲区（Issue #175）。
	var pin runtime.Pinner
	pin.Pin(&info)
	defer pin.Unpin()
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func assignToJob(job windows.Handle, pid int) error {
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return windows.AssignProcessToJobObject(job, h)
}

// resumeMainThread 恢复以 CREATE_SUSPENDED 创建的进程的主线程。
// os/exec 不暴露主线程句柄，所以这里用线程快照找到该进程唯一的线程（进程仍挂起，只有主线程）。
func resumeMainThread(pid int) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	var te windows.ThreadEntry32
	te.Size = uint32(unsafe.Sizeof(te))
	if err := windows.Thread32First(snap, &te); err != nil {
		return err
	}
	resumed := 0
	for {
		if te.OwnerProcessID == uint32(pid) {
			th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, te.ThreadID)
			if err != nil {
				return err
			}
			_, rerr := windows.ResumeThread(th)
			_ = windows.CloseHandle(th)
			if rerr != nil {
				return rerr
			}
			resumed++
		}
		if err := windows.Thread32Next(snap, &te); err != nil {
			break
		}
	}
	if resumed != 1 {
		return fmt.Errorf("预期恢复 1 个线程，实际 %d 个", resumed)
	}
	return nil
}

type jobBasicAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
}

func jobActive(job windows.Handle) (int, error) {
	var acct jobBasicAccounting
	// x/sys/windows 以 uintptr 接收缓冲区地址，栈增长会让它指向旧栈，所以调用期间固定缓冲区（Issue #175）。
	var pin runtime.Pinner
	pin.Pin(&acct)
	defer pin.Unpin()
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&acct)), uint32(unsafe.Sizeof(acct)), nil); err != nil {
		return -1, err
	}
	return int(acct.ActiveProcesses), nil
}

var procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// inAnyJob：进程是否已在某个 Job 里（job 参数为 0 表示“任意 Job”）。
func inAnyJob(h windows.Handle) (bool, error) {
	var res int32
	r, _, err := procIsProcessInJob.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&res)))
	if r == 0 {
		return false, err
	}
	return res != 0, nil
}

// ---- kernel 的受管进程树 --------------------------------------------------------

type tree struct {
	dir, mech string
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	exited    chan struct{}
	job       windows.Handle
}

func startTree(dir, mech, extra string) (*tree, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	t := &tree{dir: dir, mech: mech, exited: make(chan struct{})}
	cmd, external := pluginCmd(self, dir, mech, extra)
	var flags uint32
	if hasExtra(extra, extraCtrlBreak) {
		flags |= windows.CREATE_NEW_PROCESS_GROUP // CTRL_BREAK_EVENT 只能发给进程组（组 ID == 进程 ID）
	}
	useJob := mech == mechJob || mech == mechJobLate
	if mech == mechJob {
		flags |= windows.CREATE_SUSPENDED
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
	if t.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if useJob {
		if t.job, err = newJob(hasExtra(extra, extraJobBreakaway), false); err != nil {
			return nil, fmt.Errorf("创建 Job 失败：%w", err)
		}
	}
	if err := cmd.Start(); err != nil {
		t.closeJob()
		return nil, err
	}
	t.cmd = cmd
	registerDirect(dir, external, cmd.Process.Pid)
	go func() { _ = cmd.Wait(); close(t.exited) }()

	switch mech {
	case mechJob:
		// 进程此刻仍挂起，尚未执行任何用户代码，也就不可能已经派生出逃逸的孙进程。
		if err := assignToJob(t.job, cmd.Process.Pid); err != nil {
			_ = cmd.Process.Kill()
			return nil, fmt.Errorf("AssignProcessToJobObject 失败：%w", err)
		}
		appendLine(dir, "kernel.assign", "ok")
		if err := resumeMainThread(cmd.Process.Pid); err != nil {
			_ = cmd.Process.Kill()
			return nil, fmt.Errorf("ResumeThread 失败：%w", err)
		}
	case mechJobLate:
		// 对照组：进程已在运行，延迟之后才加入 Job；加入之前派生的孙进程不会被追溯纳入。
		// 等插件把孙进程都登记好（plugin.ready）再入 Job，而不是靠固定 sleep：高负载下孙进程可能迟迟未启动。
		if !waitFile(dir, "plugin.ready", 10*time.Second) {
			_ = cmd.Process.Kill()
			t.closeJob()
			return nil, fmt.Errorf("对照组：10 秒内等不到 plugin.ready，无法确定“延后入 Job”的时机")
		}
		if err := assignToJob(t.job, cmd.Process.Pid); err != nil {
			return nil, fmt.Errorf("AssignProcessToJobObject 失败：%w", err)
		}
		appendLine(dir, "kernel.assign", "late-ok")
	}
	return t, nil
}

// closeJob 关闭 Job 句柄（KILL_ON_JOB_CLOSE：Job 里的进程随之被终止）；仅用于 startTree 的失败路径。
func (t *tree) closeJob() {
	if t.job != 0 {
		_ = windows.CloseHandle(t.job)
		t.job = 0
	}
}

// directTerm：Windows 没有 SIGTERM，最接近的“礼貌”信号是 CTRL_BREAK_EVENT（要求进程组与共享控制台）。
func (t *tree) directTerm() {
	err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(t.cmd.Process.Pid))
	appendLine(t.dir, "kernel.result", fmt.Sprintf("direct_ctrl_break_err=%v", err))
}
func (t *tree) directKill() { _ = t.cmd.Process.Kill() }

func (t *tree) requestShutdown(extra string) {
	if hasExtra(extra, extraCtrlBreak) {
		err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(t.cmd.Process.Pid))
		if err != nil {
			appendLine(t.dir, "kernel.result", "ctrl_break=error: "+err.Error())
		} else {
			appendLine(t.dir, "kernel.result", "ctrl_break=sent")
		}
		return
	}
	_, _ = io.WriteString(t.stdin, "shutdown\n")
}

func (t *tree) waitPluginExit(d time.Duration) bool {
	select {
	case <-t.exited:
		return true
	case <-time.After(d):
		return false
	}
}

func (t *tree) groupAlive() bool {
	if t.job != 0 {
		n, err := jobActive(t.job)
		return err != nil || n > 0
	}
	select {
	case <-t.exited:
		return false
	default:
		return true
	}
}

func (t *tree) forceTree(time.Duration) string {
	if t.job != 0 {
		n, err := jobActive(t.job)
		if err == nil && n == 0 {
			return "none-needed"
		}
		if err := windows.TerminateJobObject(t.job, 1); err != nil {
			return "job-terminate-failed: " + err.Error()
		}
		return fmt.Sprintf("job-terminate(active=%d)", n)
	}
	select {
	case <-t.exited:
		return "none-needed"
	default:
		_ = t.cmd.Process.Kill()
		return "kill-plugin-only"
	}
}

func (t *tree) finish() string { return "n/a" }

// ---- 与 POSIX 对称的空实现 ------------------------------------------------------

func killOwnGroup() {}

func escapeGroup(string) (string, error) {
	return "", errors.New("没有 setsid/setpgid（POSIX 专有）")
}

func runWatchdog(string) int { return 2 }

// ---- 内核环境记录 / daemon / 孙进程逃逸尝试 -------------------------------------------

func recordKernelEnv(dir string) {
	in, err := inAnyJob(windows.CurrentProcess())
	if err != nil {
		appendLine(dir, "kernel.env", "in_job=unknown: "+err.Error())
		return
	}
	appendLine(dir, "kernel.env", fmt.Sprintf("in_job=%v", in))
}

// launchDaemon 模拟“桌面外壳拉起应当常驻的 daemon”：daemon 不属于插件树，登记名为 daemon。
func launchDaemon(dir, extra string) {
	var flags uint32
	switch {
	case hasExtra(extra, extraDaemonBreak):
		flags = windows.CREATE_BREAKAWAY_FROM_JOB
	case hasExtra(extra, extraDaemonNormal):
	default:
		return
	}
	res := startSleeper(dir, "daemon", flags)
	appendLine(dir, "daemon.result", res)
}

// spawnWinEscapes 在插件（已在 Job 内）里尝试两种“逃逸”创建方式并记录结果。
func spawnWinEscapes(dir, _ string) {
	appendLine(dir, "winescape.result", "breakaway: "+startSleeper(dir, "breakaway", windows.CREATE_BREAKAWAY_FROM_JOB))
	appendLine(dir, "winescape.result", "detached: "+startSleeper(dir, "detached", windows.DETACHED_PROCESS|windows.CREATE_NEW_PROCESS_GROUP))
}

func startSleeper(dir, name string, flags uint32) string {
	self, err := os.Executable()
	if err != nil {
		return "error: " + err.Error()
	}
	c := exec.Command(self)
	c.Env = roleEnv("sleeper", dir, envName+"="+name)
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
	if err := c.Start(); err != nil {
		return "error: " + err.Error()
	}
	go func() { _ = c.Wait() }()
	if err := waitPIDs(dir, []string{name}, 5*time.Second); err != nil {
		return "error: " + err.Error()
	}
	return "ok"
}

// ---- harness 侧的进程引用 --------------------------------------------------------

// procRef 在登记 pid 时就打开进程句柄：之后即使 PID 被系统复用，句柄仍指向原进程，不会误判或误杀。
type procRef struct {
	pid int
	h   windows.Handle
}

func openRef(pid int) (procRef, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return procRef{pid: pid}, err
	}
	return procRef{pid: pid, h: h}, nil
}

func (r procRef) alive() bool {
	if r.h == 0 {
		return false // 打开失败（进程已不存在）
	}
	ev, err := windows.WaitForSingleObject(r.h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

func (r procRef) kill() {
	if r.h != 0 {
		_ = windows.TerminateProcess(r.h, 1)
	}
}

func (r procRef) close() {
	if r.h != 0 {
		_ = windows.CloseHandle(r.h)
	}
}

func (r procRef) stop() {}

func killProcess(p *os.Process) { _ = p.Kill() }

// outerJob 是 harness 为场景 6 创建的“外层 Job”，模拟桌面外壳 / CI runner 已经把内核放进了 Job。
type outerJob struct{ h windows.Handle }

func newOuterJob(breakawayOK, silentBreakaway bool) (*outerJob, error) {
	h, err := newJob(breakawayOK, silentBreakaway)
	if err != nil {
		return nil, err
	}
	return &outerJob{h: h}, nil
}

func (o *outerJob) close() {
	if o != nil && o.h != 0 {
		_ = windows.CloseHandle(o.h)
		o.h = 0
	}
}

// startKernel 启动 kernel 角色进程。outer 非空时按“挂起 → 加入外层 Job → 恢复”启动。
func startKernel(cmd *exec.Cmd, extra string, outer *outerJob) error {
	flags := uint32(windows.CREATE_NO_WINDOW) // 带一个隐藏控制台（CTRL_BREAK 需要共享控制台）
	if hasExtra(extra, extraNoConsole) {
		flags = windows.DETACHED_PROCESS // 无控制台：模拟桌面外壳拉起的 daemon
	}
	if outer != nil {
		flags |= windows.CREATE_SUSPENDED
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
	if err := cmd.Start(); err != nil {
		return err
	}
	if outer == nil {
		return nil
	}
	if err := assignToJob(outer.h, cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	if err := resumeMainThread(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	return nil
}

// harnessInJob 记录 harness 自己（终端 / CI runner）是否已经在 Job 里。
func harnessInJob() string {
	in, err := inAnyJob(windows.CurrentProcess())
	if err != nil {
		return "unknown(" + err.Error() + ")"
	}
	if in {
		return "yes"
	}
	return "no"
}

// ---- 进程快照 -------------------------------------------------------------------

type procInfo struct {
	pid, ppid int
	name      string
}

func snapshotProcs() ([]procInfo, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return nil, err
	}
	var out []procInfo
	for {
		out = append(out, procInfo{pid: int(pe.ProcessID), ppid: int(pe.ParentProcessID), name: windows.UTF16ToString(pe.ExeFile[:])})
		if err := windows.Process32Next(snap, &pe); err != nil {
			break
		}
	}
	return out, nil
}

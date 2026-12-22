//go:build windows

package proctree

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// jobEmptyWait 是 TerminateJobObject 之后等待 Job 里的活动进程数归零的上限（变量以便测试缩短它）。
var jobEmptyWait = 5 * time.Second

// jobActiveFn 查询 Job 里的活动进程数；测试替换它来模拟“强杀后仍观察到残留”。
var jobActiveFn = jobActive

// tree 是 Windows 上的受管进程树：一个 Job Object。
type tree struct {
	lifecycle

	mu  sync.Mutex
	job windows.Handle // 0 表示已关闭
}

// newTree 创建 Job：KILL_ON_JOB_CLOSE，不设 BREAKAWAY_OK，句柄不可继承（内核之外没有任何进程持有它，
// 所以内核崩溃或被 TerminateProcess 时 OS 关闭句柄，整个 Job 随之被杀）。
func newTree() (*tree, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if err := setJobInfo(job, windows.JobObjectExtendedLimitInformation, &info); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &tree{lifecycle: newLifecycle(), job: job}, nil
}

// checkCmd：Windows 上没有与 Job 冲突的 SysProcAttr 字段（CREATE_SUSPENDED 是按位或进去的）。
func checkCmd(*exec.Cmd) error { return nil }

// prepare 让进程以挂起状态创建：加入 Job 之前它没有执行过任何指令，也就不可能已经派生出会逃逸的孙进程。
func (t *tree) prepare(cmd *exec.Cmd) error {
	// 先拷贝再修改，不改动调用方可能共享的 SysProcAttr。
	attr := &syscall.SysProcAttr{}
	if cmd.SysProcAttr != nil {
		*attr = *cmd.SysProcAttr
	}
	attr.CreationFlags |= windows.CREATE_SUSPENDED
	cmd.SysProcAttr = attr
	return nil
}

// attach：AssignProcessToJobObject → ResumeThread。
func (t *tree) attach(pid int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := assignToJob(t.job, pid); err != nil {
		return fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	if err := resumeThreads(pid); err != nil {
		return fmt.Errorf("ResumeThread: %w", err)
	}
	return nil
}

// abort 关闭 Job 句柄（KILL_ON_JOB_CLOSE 会杀死其中的进程）。
func (t *tree) abort() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeLocked()
}

// leaderExited：Windows 没有 pgid 复用问题，Job 句柄一直握在内核手里，无事可做。
func (t *tree) leaderExited() {}

// kill 立即终止 Job 里的全部进程（不关闭句柄）。
func (t *tree) kill() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		_ = windows.TerminateJobObject(t.job, 1)
	}
}

// terminate：grace > 0 时先等直接子进程自行退出（调用方应已经经应用层 Shutdown 请求退出），
// 退出后或超时立即 TerminateJobObject 清理仍在 Job 里的子孙，确认 Job 清空后关闭句柄。
func (t *tree) terminate(grace time.Duration, leaderDone <-chan struct{}) error {
	t.mu.Lock()
	closed := t.job == 0
	t.mu.Unlock()
	if closed {
		return nil
	}
	if grace > 0 {
		timer := time.NewTimer(grace)
		select {
		case <-leaderDone:
		case <-timer.C:
		}
		timer.Stop()
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return nil
	}
	if err := windows.TerminateJobObject(t.job, 1); err != nil {
		return fmt.Errorf("proctree: TerminateJobObject: %w", err)
	}
	if !t.waitJobEmptyLocked(jobEmptyWait) {
		// 保持 Job 句柄打开（仍然武装）：调用方可以按契约再次 Terminate，内核退出时 KILL_ON_JOB_CLOSE 仍会兜底清理。
		return fmt.Errorf("proctree: TerminateJobObject 后 %v 内 Job 仍有活动进程", jobEmptyWait)
	}
	t.closeLocked()
	return nil
}

func (t *tree) closeLocked() {
	if t.job != 0 {
		_ = windows.CloseHandle(t.job)
		t.job = 0
	}
	t.markReleased()
}

func (t *tree) waitJobEmptyLocked(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		n, err := jobActiveFn(t.job)
		if err == nil && n == 0 {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- Win32 辅助 -----------------------------------------------------------------

func assignToJob(job windows.Handle, pid int) error {
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return windows.AssignProcessToJobObject(job, h)
}

// resumeThreads 恢复以 CREATE_SUSPENDED 创建的进程。os/exec 不暴露主线程句柄，所以经线程快照找到属于该 pid 的线程。
// 挂起的新进程只有主线程：先收集全部属于它的线程 ID，不恰好是一个就报错且不恢复任何线程，
// 这样被注入了额外线程的进程不会执行任何指令；恰好一个时恢复它，并确认它确实处于挂起状态。
func resumeThreads(pid int) error {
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
	var tids []uint32
	for {
		if te.OwnerProcessID == uint32(pid) {
			tids = append(tids, te.ThreadID)
		}
		if err := windows.Thread32Next(snap, &te); err != nil {
			if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				return err
			}
			break
		}
	}
	if len(tids) != 1 {
		return fmt.Errorf("预期挂起进程恰有 1 个线程，实际有 %d 个，未恢复任何线程", len(tids))
	}
	th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, tids[0])
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(th) }()
	prev, err := windows.ResumeThread(th)
	if err != nil {
		return err
	}
	if prev == 0 {
		return errors.New("主线程原本就没有被挂起")
	}
	return nil
}

// setJobInfo 与 queryJobInfo 是本包读写 Job 信息的唯一入口（guard_test.go 机械检查）。
//
// x/sys/windows 的这两个函数以 uintptr 接收缓冲区地址，又是普通 Go 函数：缓冲区若在 goroutine 栈上，进入函数时发生的栈增长会把它搬走，
// 而 uintptr 不会随之更新，系统就会读写旧栈——查询“成功”但缓冲区仍是全零（Issue #175）。所以调用期间必须用 runtime.Pinner 固定缓冲区。
func setJobInfo[T any](job windows.Handle, class uint32, info *T) error {
	var pin runtime.Pinner
	pin.Pin(info)
	defer pin.Unpin()
	_, err := windows.SetInformationJobObject(job, class, uintptr(unsafe.Pointer(info)), uint32(unsafe.Sizeof(*info)))
	return err
}

func queryJobInfo[T any](job windows.Handle, class int32, info *T) error {
	var pin runtime.Pinner
	pin.Pin(info)
	defer pin.Unpin()
	return windows.QueryInformationJobObject(job, class, uintptr(unsafe.Pointer(info)), uint32(unsafe.Sizeof(*info)), nil)
}

type jobBasicAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
}

func jobActive(job windows.Handle) (int, error) {
	var acct jobBasicAccounting
	if err := queryJobInfo(job, windows.JobObjectBasicAccountingInformation, &acct); err != nil {
		return -1, err
	}
	return int(acct.ActiveProcesses), nil
}

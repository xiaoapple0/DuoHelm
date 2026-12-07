//go:build windows

package proctree

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// jobEmptyWait 是 TerminateJobObject 之后等待 Job 里的活动进程数归零的上限。
const jobEmptyWait = 5 * time.Second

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
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &tree{lifecycle: newLifecycle(), job: job}, nil
}

// prepare 让进程以挂起状态创建：加入 Job 之前它没有执行过任何指令，也就不可能已经派生出会逃逸的孙进程。
func (t *tree) prepare(cmd *exec.Cmd) error {
	attr := cmd.SysProcAttr
	if attr == nil {
		attr = &syscall.SysProcAttr{}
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
	empty := t.waitJobEmptyLocked(jobEmptyWait)
	// 即使没能确认清空也关闭句柄：KILL_ON_JOB_CLOSE 会再杀一次，不留一个永远打开的 Job。
	t.closeLocked()
	if !empty {
		return fmt.Errorf("proctree: TerminateJobObject 后 %v 内 Job 仍有活动进程", jobEmptyWait)
	}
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
		n, err := jobActive(t.job)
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

// resumeThreads 恢复以 CREATE_SUSPENDED 创建的进程。os/exec 不暴露主线程句柄，所以经线程快照找到属于该 pid 的线程；
// 挂起进程只有主线程。必须恰好有一个线程被从“挂起计数 > 0”恢复，否则报错而不是带病运行（例如进程里被注入了别的线程，
// 或者主线程根本没被挂起）。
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
	owned, resumed := 0, 0
	for {
		if te.OwnerProcessID == uint32(pid) {
			owned++
			th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, te.ThreadID)
			if err != nil {
				return err
			}
			prev, rerr := windows.ResumeThread(th)
			_ = windows.CloseHandle(th)
			if rerr != nil {
				return rerr
			}
			if prev > 0 {
				resumed++
			}
		}
		if err := windows.Thread32Next(snap, &te); err != nil {
			if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				return err
			}
			break
		}
	}
	if owned != 1 || resumed != 1 {
		return fmt.Errorf("预期恢复 1 个挂起线程，实际该进程有 %d 个线程、其中 %d 个被恢复", owned, resumed)
	}
	return nil
}

type jobBasicAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
}

func jobActive(job windows.Handle) (int, error) {
	var acct jobBasicAccounting
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&acct)), uint32(unsafe.Sizeof(acct)), nil); err != nil {
		return -1, err
	}
	return int(acct.ActiveProcesses), nil
}

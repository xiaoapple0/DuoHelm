//go:build windows

// Package winjob 构造探针 7.1 要求的两个对照 Job Object：都设置 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE，
// 一个同时设置 JOB_OBJECT_LIMIT_BREAKAWAY_OK、一个不设置。不依赖宿主或 runner 碰巧把外壳放进了什么 Job，
// 由检查程序“以挂起方式创建外壳进程 → 加入 Job → 恢复”，保证外壳的整个生命周期都在 Job 里。
package winjob

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// x/sys/windows 没有封装 IsProcessInJob，直接调 kernel32。
var procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// Job 是一个带 KILL_ON_JOB_CLOSE 的 Job Object。
type Job struct {
	h           windows.Handle
	BreakawayOK bool
}

// New 创建 Job；breakawayOK 为 true 时额外设置 JOB_OBJECT_LIMIT_BREAKAWAY_OK。
func New(breakawayOK bool) (*Job, error) {
	h, err := windows.CreateJobObject(nil, nil) // 句柄不可继承：子进程拿不到它，关闭本句柄才会触发 KILL_ON_JOB_CLOSE
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if breakawayOK {
		info.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	}
	// x/sys/windows 以 uintptr 接收缓冲区地址，栈增长会让它指向旧栈，所以调用期间固定缓冲区（Issue #175）。
	var pin runtime.Pinner
	pin.Pin(&info)
	defer pin.Unpin()
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &Job{h: h, BreakawayOK: breakawayOK}, nil
}

// Close 关闭 Job 句柄；Job 里仍存活的进程会被系统终止（KILL_ON_JOB_CLOSE）。
func (j *Job) Close() error { return windows.CloseHandle(j.h) }

// Proc 是一个已加入 Job 的外壳进程。
type Proc struct {
	PID    uint32
	handle windows.Handle
	thread windows.Handle
}

// StartInJob 以挂起方式创建进程、加入 Job、确认确实在 Job 内后恢复运行。
// 子进程不继承任何句柄（含 Job 句柄与标准输入输出）；env 为空时继承当前环境。
func (j *Job) StartInJob(args, env []string) (*Proc, error) {
	cmdline, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(args))
	if err != nil {
		return nil, err
	}
	var envBlock *uint16
	if len(env) > 0 {
		var blk []uint16
		for _, e := range env {
			u, err := syscall.UTF16FromString(e)
			if err != nil {
				return nil, err
			}
			blk = append(blk, u...)
		}
		envBlock = &append(blk, 0)[0]
	}
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_UNICODE_ENVIRONMENT)
	if err := windows.CreateProcess(nil, cmdline, nil, nil, false, flags, envBlock, nil, &si, &pi); err != nil {
		return nil, fmt.Errorf("CreateProcess(suspended): %w", err)
	}
	p := &Proc{PID: pi.ProcessId, handle: pi.Process, thread: pi.Thread}
	if err := windows.AssignProcessToJobObject(j.h, p.handle); err != nil {
		p.Kill()
		return nil, fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	if in, err := j.Contains(p.handle); err != nil || !in {
		p.Kill()
		return nil, fmt.Errorf("外壳未在 Job 内（in=%v err=%v）：对照无效", in, err)
	}
	if _, err := windows.ResumeThread(p.thread); err != nil {
		p.Kill()
		return nil, fmt.Errorf("ResumeThread: %w", err)
	}
	return p, nil
}

// Contains 报告进程句柄对应的进程是否在本 Job 内。
func (j *Job) Contains(process windows.Handle) (bool, error) {
	var in int32 // BOOL
	r, _, err := procIsProcessInJob.Call(uintptr(process), uintptr(j.h), uintptr(unsafe.Pointer(&in)))
	if r == 0 {
		return false, fmt.Errorf("IsProcessInJob: %w", err)
	}
	return in != 0, nil
}

// PIDInJob 报告 pid 对应的进程是否在本 Job 内（进程已不存在时返回错误）。
func (j *Job) PIDInJob(pid uint32) (bool, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return j.Contains(h)
}

// PIDInAnyJob 报告 pid 对应的进程是否在任何 Job 内（含宿主的外层 Job）。
// 嵌套 Job 下，“脱离了内层 Job”不等于“脱离了所有 Job”，对照结果里要把两者分开记录。
func PIDInAnyJob(pid uint32) (bool, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var in int32
	r, _, err := procIsProcessInJob.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&in)))
	if r == 0 {
		return false, fmt.Errorf("IsProcessInJob: %w", err)
	}
	return in != 0, nil
}

// Kill 强杀进程（等价于 taskkill /F）并释放句柄。
func (p *Proc) Kill() {
	_ = windows.TerminateProcess(p.handle, 1)
	p.Close()
}

// Wait 等待进程退出，最多 ms 毫秒，返回是否已退出。
func (p *Proc) Wait(ms uint32) bool {
	ev, err := windows.WaitForSingleObject(p.handle, ms)
	return err == nil && ev == windows.WAIT_OBJECT_0
}

// Close 释放进程与线程句柄（不终止进程）。
func (p *Proc) Close() {
	if p.thread != 0 {
		_ = windows.CloseHandle(p.thread)
		p.thread = 0
	}
	if p.handle != 0 {
		_ = windows.CloseHandle(p.handle)
		p.handle = 0
	}
}

// KillPID 按 pid 强杀进程；进程已不存在不算错误。
func KillPID(pid uint32) error {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		if err == windows.ERROR_INVALID_PARAMETER { // 进程已不存在
			return nil
		}
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return windows.TerminateProcess(h, 1)
}

// CurrentProcessInAnyJob 报告当前进程是否已被宿主放进某个 Job（runner / 终端 / IDE 常见）。
// 只用于在结果里记录环境：对照结论不依赖它，因为对照 Job 由本包自己构造。
func CurrentProcessInAnyJob() (bool, error) {
	var in int32
	r, _, err := procIsProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&in)))
	if r == 0 {
		return false, fmt.Errorf("IsProcessInJob: %w", err)
	}
	return in != 0, nil
}

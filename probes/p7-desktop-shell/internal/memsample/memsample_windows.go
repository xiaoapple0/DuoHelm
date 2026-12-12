//go:build windows

package memsample

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

const defaultMetric = "private-working-set"

// processMemoryCountersEx2 是 PROCESS_MEMORY_COUNTERS_EX2；其中 PrivateWorkingSetSize 与任务管理器“内存”列同口径。
type processMemoryCountersEx2 struct {
	cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
	PrivateUsage               uintptr
	PrivateWorkingSetSize      uintptr
	SharedCommitUsage          uint64
}

var procGetProcessMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

func listProcs() ([]procInfo, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []procInfo
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		out = append(out, procInfo{pid: int(e.ProcessID), ppid: int(e.ParentProcessID), name: windows.UTF16ToString(e.ExeFile[:])})
	}
	return out, nil
}

// extraProcs：Windows 的 msedgewebview2 辅助进程是外壳的后代，不需要按名字补充。
func extraProcs([]procInfo, []int) []int { return nil }

func memBytes(p procInfo) (uint64, string, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(p.pid))
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var c processMemoryCountersEx2
	c.cb = uint32(unsafe.Sizeof(c))
	if r, _, callErr := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), uintptr(c.cb)); r == 0 {
		return 0, "", fmt.Errorf("GetProcessMemoryInfo(pid=%d): %w", p.pid, callErr)
	}
	return uint64(c.PrivateWorkingSetSize), defaultMetric, nil
}

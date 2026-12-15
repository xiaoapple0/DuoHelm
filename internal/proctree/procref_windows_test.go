//go:build windows

package proctree

import "golang.org/x/sys/windows"

// procRef 在登记 pid 时就打开进程句柄：之后即使 PID 被系统复用，句柄仍指向原进程，不会误判或误杀。
type procRef struct{ h windows.Handle }

func openRef(pid int) (procRef, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return procRef{}, err
	}
	return procRef{h: h}, nil
}

func (r procRef) alive() bool {
	if r.h == 0 {
		return false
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

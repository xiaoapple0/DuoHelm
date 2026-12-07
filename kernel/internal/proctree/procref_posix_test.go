//go:build linux || darwin

package proctree

import "syscall"

// procRef 引用一个被测进程。POSIX 上按 pid 判断；僵尸（已退出、等待被回收）视为已退出。
type procRef struct{ pid int }

func openRef(pid int) (procRef, error) { return procRef{pid: pid}, nil }

func (r procRef) alive() bool {
	if r.pid <= 1 { // kill(0, 0) 与 kill(1, 0) 不能当成“被测进程存活”
		return false
	}
	err := syscall.Kill(r.pid, 0)
	if err != nil && err != syscall.EPERM {
		return false
	}
	return !isZombie(r.pid)
}

func (r procRef) kill() {
	if r.pid > 1 {
		_ = syscall.Kill(r.pid, syscall.SIGKILL)
	}
}

func (r procRef) close() {}

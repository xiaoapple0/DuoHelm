//go:build linux || darwin

package proctree

import (
	"errors"
	"sync/atomic"
	"syscall"
)

// procRef 引用一个被测进程。POSIX 上按 pid 判断；僵尸（已退出、等待被回收）视为已退出。
// 一旦观察到进程已退出就永久记住（gone）：之后 pid 可能被系统复用，kill 不得再向它发信号。
type procRef struct {
	pid  int
	gone *atomic.Bool
}

func openRef(pid int) (procRef, error) { return procRef{pid: pid, gone: new(atomic.Bool)}, nil }

func (r procRef) alive() bool {
	if r.gone.Load() {
		return false
	}
	if r.pid <= 1 { // kill(0, 0) 与 kill(1, 0) 不能当成“被测进程存活”
		r.gone.Store(true)
		return false
	}
	err := syscall.Kill(r.pid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		r.gone.Store(true)
		return false
	}
	if isZombie(r.pid) {
		r.gone.Store(true)
		return false
	}
	return true
}

// kill 只在从未观察到进程退出时才强杀（测试结束的兜底清理）。
func (r procRef) kill() {
	if r.alive() {
		_ = syscall.Kill(r.pid, syscall.SIGKILL)
	}
}

func (r procRef) close() {}

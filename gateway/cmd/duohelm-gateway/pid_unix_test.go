//go:build !windows

package main

import (
	"os"
	"syscall"
)

// pidAlive 判断 pid 是否仍存在：信号 0 只做存在性探测。
func pidAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

func killPID(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

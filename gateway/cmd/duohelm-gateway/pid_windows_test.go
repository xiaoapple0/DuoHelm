//go:build windows

package main

import (
	"os"
	"syscall"
)

const (
	processQueryLimitedInformation = 0x1000
	stillActive                    = 259
)

// pidAlive 判断 pid 对应的进程是否仍在运行：已退出的进程对象可能因为仍有句柄而存在，
// 所以不能只看 OpenProcess 是否成功，要看退出码是否为 STILL_ACTIVE。
func pidAlive(pid int) bool {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = syscall.CloseHandle(h) }()
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return true // 无法判断时按“仍存活”处理：让断言暴露问题，而不是静默放过
	}
	return code == stillActive
}

func killPID(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

//go:build darwin

package main

import "golang.org/x/sys/unix"

// isZombie 经 sysctl kern.proc.pid 读取进程状态，SZOMB == 5。
func isZombie(pid int) bool {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return false
	}
	return kp.Proc.P_stat == 5
}

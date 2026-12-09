//go:build unix

package secrets

import "syscall"

// processAlive 报告 pid 对应的进程是否还存在（发信号 0 只做存在性检查）。
func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

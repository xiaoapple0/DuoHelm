//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// detachDaemon 让 cmd 以桌面外壳拉起 daemon 的方式启动：没有控制台（DETACHED_PROCESS）、独立进程组（CREATE_NEW_PROCESS_GROUP）。
// 这样的进程收不到 Ctrl+C / Ctrl+Break，也不会触发 Go 映射的 SIGTERM——有序停机只能经 Shutdown RPC。
// 数值取自 Win32 文档：DETACHED_PROCESS 0x8，CREATE_NEW_PROCESS_GROUP 0x200。
func detachDaemon(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x8 | 0x200}
}

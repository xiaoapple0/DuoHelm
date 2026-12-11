//go:build windows

package shellcore

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// 进程创建标志（取自 Windows API，Go 标准库只导出了其中一部分）。
const (
	detachedProcess       = 0x00000008 // DETACHED_PROCESS：不继承控制台
	createNewProcessGroup = 0x00000200 // CREATE_NEW_PROCESS_GROUP：不接收父进程的 Ctrl+C
	createBreakawayJob    = 0x01000000 // CREATE_BREAKAWAY_FROM_JOB：脱离父进程所在 Job（Job 须设置 BREAKAWAY_OK）
)

// detachMethods 依次尝试：先带 CREATE_BREAKAWAY_FROM_JOB 脱离 Job；
// Job 不允许 breakaway 时该标志会让 CreateProcess 失败（ERROR_ACCESS_DENIED），
// 再退回不带该标志的拉起——此时内核无法脱离 Job，会随 Job 关闭一起被回收，只能如实记录。
func detachMethods() []detachMethod {
	base := uint32(detachedProcess | createNewProcessGroup)
	return []detachMethod{
		{name: "windows:detached+newgroup+breakaway", apply: func(c *exec.Cmd) {
			c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: base | createBreakawayJob, HideWindow: true}
		}},
		{name: "windows:detached+newgroup(fallback,no-breakaway)", apply: func(c *exec.Cmd) {
			c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: base, HideWindow: true}
		}},
	}
}

// isConnRefused：Windows 上 syscall.ECONNREFUSED 是 Go 自造的编号，网络栈返回的是 WSAECONNREFUSED（10061），两个都要认。
func isConnRefused(err error) bool {
	return errors.Is(err, syscall.Errno(windows.WSAECONNREFUSED)) || errors.Is(err, syscall.ECONNREFUSED)
}

func isBreakawayDenied(err error) bool {
	return errors.Is(err, syscall.Errno(windows.ERROR_ACCESS_DENIED))
}

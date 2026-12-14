//go:build windows

package daemonctl

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// detachFlags 是不带 breakaway 的脱离标志：没有控制台（DETACHED_PROCESS）、独立进程组（CREATE_NEW_PROCESS_GROUP，
// 外壳控制台的 Ctrl+C / Ctrl+Break 不会送达）。
const detachFlags = windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP

// breakawayFlags 在 detachFlags 之外加上 CREATE_BREAKAWAY_FROM_JOB：外壳若在作业对象里（例如被某个启动器或 CI 放进作业），
// 作业被关闭时会杀掉其中所有进程；breakaway 让 daemon 脱离作业，外壳被作业杀掉时 daemon 继续存活。
const breakawayFlags = detachFlags | windows.CREATE_BREAKAWAY_FROM_JOB

// detachAttempts 是 Windows 的脱离方案：先带 breakaway；作业对象没有设置 JOB_OBJECT_LIMIT_BREAKAWAY_OK 时
// CreateProcess 以 ERROR_ACCESS_DENIED 失败，此时回退为不带 breakaway（daemon 仍脱离控制台与进程组，但仍属于外壳的作业）。
func detachAttempts() []detachAttempt {
	return []detachAttempt{
		{name: "detached+breakaway", attr: &syscall.SysProcAttr{CreationFlags: breakawayFlags}, fallback: isAccessDenied},
		{name: "detached", attr: &syscall.SysProcAttr{CreationFlags: detachFlags}},
	}
}

// isAccessDenied 判断启动错误是否是 ERROR_ACCESS_DENIED（os/exec 把 CreateProcess 的错误码包在 *PathError / *os.SyscallError 里，errors.Is 能穿透）。
func isAccessDenied(err error) bool { return errors.Is(err, windows.ERROR_ACCESS_DENIED) }

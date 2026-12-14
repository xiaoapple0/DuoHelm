//go:build unix

package daemonctl

import "syscall"

// detachAttempts 是 POSIX 的脱离方案：Setsid 让 daemon 成为新会话的领头进程，没有控制终端，
// 外壳退出、崩溃或其会话 / 进程组收到 SIGHUP 与 SIGINT 都不会波及它。只有这一种方案。
func detachAttempts() []detachAttempt {
	return []detachAttempt{{name: "setsid", attr: &syscall.SysProcAttr{Setsid: true}}}
}

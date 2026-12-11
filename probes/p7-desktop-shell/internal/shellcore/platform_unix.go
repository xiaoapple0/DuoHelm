//go:build !windows

package shellcore

import (
	"errors"
	"os/exec"
	"syscall"
)

// detachMethods 返回依次尝试的脱离手段。POSIX 只有一种：setsid 新会话，
// 脱离外壳的进程组与控制终端，外壳退出（含终端挂断的 SIGHUP）不会波及内核。
func detachMethods() []detachMethod {
	return []detachMethod{{name: "posix:setsid", apply: func(c *exec.Cmd) {
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}}}
}

func isConnRefused(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }

// isBreakawayDenied 在 POSIX 上没有对应概念。
func isBreakawayDenied(error) bool { return false }

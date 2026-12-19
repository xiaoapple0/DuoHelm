//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// detachDaemon 让 cmd 以脱离终端的方式启动（新会话，没有控制终端），与外壳拉起的后台 daemon 一致。
func detachDaemon(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

//go:build !windows

package main

import (
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// prepShell 让外壳自成进程组，这样对“外壳所在进程组”发 SIGHUP 不会波及本检查程序。
func prepShell(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func killPID(pid int) { _ = unix.Kill(pid, unix.SIGKILL) }

func (c *checker) platformChecks() {
	c.sessionAndHUP()
}

// 7.1 验证 4：内核用 setsid 新会话脱离外壳的进程组与控制终端；外壳所在进程组收到 SIGHUP（终端挂断）后内核不受影响。
func (c *checker) sessionAndHUP() {
	dir, id := c.scenarioDir("posix-session")
	sh, err := c.startShell(dir, id)
	if err != nil {
		c.add("7.1-4", "POSIX setsid 脱离", fail, "启动外壳失败: %v", err)
		return
	}
	st, err := c.waitDaemon(dir, sh)
	if err != nil {
		c.add("7.1-4", "POSIX setsid 脱离", fail, "%v", err)
		return
	}
	shellPID := sh.cmd.Process.Pid
	dsid, e1 := unix.Getsid(st.PID)
	dpg, e2 := unix.Getpgid(st.PID)
	ssid, e3 := unix.Getsid(shellPID)
	if e1 != nil || e2 != nil || e3 != nil {
		c.add("7.1-4", "POSIX setsid 脱离", fail, "读取会话信息失败: %v %v %v", e1, e2, e3)
		return
	}
	detail := fmt.Sprintf("内核 pid=%d sid=%d pgid=%d；外壳 pid=%d sid=%d；方式 %s", st.PID, dsid, dpg, shellPID, ssid, eventField(dir, "daemon-spawn", "method"))
	if dsid == st.PID && dpg == st.PID && dsid != ssid {
		c.add("7.1-4a", "内核是独立会话的首进程（setsid），不在外壳的会话与进程组内", pass, "%s", detail)
	} else {
		c.add("7.1-4a", "内核是独立会话的首进程（setsid），不在外壳的会话与进程组内", fail, "%s", detail)
	}

	// 对外壳所在进程组发 SIGHUP：外壳通常随之退出；内核若还在该进程组里会被一并终止。
	if err := unix.Kill(-shellPID, unix.SIGHUP); err != nil {
		c.add("7.1-4b", "外壳进程组收到 SIGHUP 后内核继续运行", fail, "发送 SIGHUP 失败: %v", err)
		return
	}
	exited := sh.waitExit(10 * time.Second)
	time.Sleep(time.Second)
	switch {
	case !daemonAlive(st):
		c.add("7.1-4b", "外壳进程组收到 SIGHUP 后内核继续运行", fail, "内核已不可连接（外壳是否退出=%v）", exited)
	case !exited:
		c.add("7.1-4b", "外壳进程组收到 SIGHUP 后内核继续运行", info, "内核存活，但外壳忽略了 SIGHUP（未退出），本项不能证明“外壳退出不波及内核”；强杀项 7.1-2 另行覆盖")
	default:
		c.add("7.1-4b", "外壳进程组收到 SIGHUP 后内核继续运行", pass, "外壳因 SIGHUP 退出，内核仍可连接。注意：向进程组发 SIGHUP 只是近似模拟，不等于控制终端真的挂断")
	}
}

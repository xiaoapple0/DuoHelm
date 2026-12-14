//go:build !windows

package proxy_test

import (
	"os"
	"syscall"
)

// stopIsGraceful 为 true 表示 terminate 让 daemon 走有序停机（会删除 api.json）。
const stopIsGraceful = true

// pidAlive 判断 pid 是否仍存在：信号 0 只做存在性探测。
func pidAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

// terminate 请求进程有序退出（SIGTERM，daemon 据此有序停机）。
func terminate(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Signal(syscall.SIGTERM)
}

// forceKill 强杀进程。
func forceKill(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

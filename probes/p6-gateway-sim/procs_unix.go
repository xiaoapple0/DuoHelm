//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// terminate 请求有序停机（SIGTERM）。
func terminate(p *os.Process) error { return p.Signal(syscall.SIGTERM) }

// takeSnapshot 列出全部进程（pid、ppid、命令行）。
func takeSnapshot() ([]procInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,args=").Output()
	if err != nil {
		return nil, err
	}
	return parseSnapshot(string(out))
}

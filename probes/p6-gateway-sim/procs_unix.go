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
	// -ww：非 TTY 下 BSD ps（macOS）与部分 procps 配置按 80 列截断，命令行尾部的 “-m duohelm_sim_echo” 会丢。
	out, err := exec.CommandContext(ctx, "ps", "-A", "-ww", "-o", "pid=,ppid=,args=").Output()
	if err != nil {
		return nil, err
	}
	return parseSnapshot(string(out))
}

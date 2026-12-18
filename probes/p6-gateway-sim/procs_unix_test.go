//go:build !windows

package main

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestTakeSnapshotKeepsLongCommandLine 守卫 takeSnapshot 的 ps 不得按终端宽度截断命令行：
// 场景 7.1 靠命令行尾部的 “-m duohelm_sim_echo” 认出 sim-echo，截断会让它恒判为 0 个而误报 FAIL。
// 用 COLUMNS=80 复现 CI 非 TTY 下的窄宽度（macOS 的 BSD ps 与 procps 都认它）。
func TestTakeSnapshotKeepsLongCommandLine(t *testing.T) {
	t.Setenv("COLUMNS", "80")
	const tail = "p6_tail_marker_9f3a1c"
	// 复合命令使 sh 不会 exec 成 sleep，命令行保持 “sh -c <长串>”，标记位于 100 字节之后。
	script := "sleep 30; exit 0 # " + strings.Repeat("x", 160) + tail
	cmd := exec.Command("sh", "-c", script)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		ps, err := takeSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range ps {
			if p.PID == cmd.Process.Pid {
				if !strings.HasSuffix(p.Cmd, tail) {
					t.Fatalf("命令行被截断: %q", p.Cmd)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("快照里找不到子进程 %d", cmd.Process.Pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

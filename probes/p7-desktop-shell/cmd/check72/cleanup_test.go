package main

import (
	"context"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/mockdaemon"
)

func waitAlive(t *testing.T, st apistate.State) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if daemonAlive(st) {
			return
		}
	}
	t.Fatal("模拟内核迟迟不可连接")
}

// 最后一个内核实例可能在检查程序最后一次轮询 api.json 之后才启动：清理时必须再读一次 api.json，
// 否则它不在“见过的内核”里，会成为残留进程（CI 的 Linux 任务真实发生过）。
func TestCleanupKillsDaemonOnlyKnownFromStateFile(t *testing.T) {
	s, err := mockdaemon.New()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, dir) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Logf("模拟内核退出: %v", err)
		}
	})
	waitAlive(t, s.State)

	var killed []int
	r := &runner{dir: dir, kill: func(pid int) { killed = append(killed, pid) }} // 从没 noteState 过这个实例
	exited := make(chan struct{})
	close(exited) // 外壳已经退出
	r.cleanup(nil, exited)
	if len(killed) != 1 || killed[0] != s.State.PID {
		t.Fatalf("应结束只存在于 api.json 里的内核 pid=%d，实际 %v", s.State.PID, killed)
	}
}

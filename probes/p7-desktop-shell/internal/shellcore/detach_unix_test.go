//go:build !windows

package shellcore

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"golang.org/x/sys/unix"
)

// 7.1 验证 4：内核用 setsid 新会话脱离外壳的进程组与控制终端。
func TestDaemonRunsInNewSession(t *testing.T) {
	cfg := testConfig(t)
	res, err := EnsureDaemon(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	pid := res.State.PID
	sid, err := unix.Getsid(pid)
	if err != nil {
		t.Fatal(err)
	}
	pgid, err := unix.Getpgid(pid)
	if err != nil {
		t.Fatal(err)
	}
	mySid, err := unix.Getsid(0)
	if err != nil {
		t.Fatal(err)
	}
	if sid != pid || pgid != pid {
		t.Fatalf("内核应是新会话的首进程：pid=%d sid=%d pgid=%d", pid, sid, pgid)
	}
	if sid == mySid {
		t.Fatalf("内核与外壳在同一会话 %d", sid)
	}
}

// startFakeShell 以独立进程组启动假外壳，等它拉起内核并就绪后返回外壳进程与内核状态。
func startFakeShell(t *testing.T) (*exec.Cmd, <-chan struct{}, apistate.State) {
	t.Helper()
	cfg := testConfig(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), roleEnv+"=shell", "P7_TEST_STATE_DIR="+cfg.StateDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // 假外壳自成进程组，对它发信号不会波及测试进程
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { // 先于 stopDaemon 与 TempDir 清理
		_ = cmd.Process.Kill()
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			t.Error("假外壳未能退出")
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := apistate.Read(cfg.StateDir); err == nil {
			if _, err := Probe(context.Background(), st); err == nil {
				return cmd, exited, st
			}
		}
		select {
		case <-exited:
			t.Fatal("假外壳在内核就绪前退出")
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("内核未在 20 秒内就绪")
	return nil, nil, apistate.State{}
}

// 7.1 验证 2 与 4：外壳被强杀、外壳所在进程组收到 SIGHUP（终端挂断的效果）后，内核继续运行。
// 内核默认不处理 SIGHUP，若它还在外壳的进程组里，这里会被一并终止。
func TestDaemonSurvivesShellDeathAndSIGHUP(t *testing.T) {
	for _, tc := range []struct {
		name string
		kill func(shellPID int) error
	}{
		{"进程组收到 SIGHUP", func(pid int) error { return unix.Kill(-pid, unix.SIGHUP) }},
		{"外壳被 SIGKILL", func(pid int) error { return unix.Kill(pid, unix.SIGKILL) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shell, exited, st := startFakeShell(t)
			if err := tc.kill(shell.Process.Pid); err != nil {
				t.Fatal(err)
			}
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				t.Fatal("外壳没有因信号退出，测试前提不成立")
			}
			time.Sleep(500 * time.Millisecond) // 给内核一个“若会被波及就该已经死了”的窗口
			if _, err := Probe(context.Background(), st); err != nil {
				t.Fatalf("外壳死后内核不可连接: %v", err)
			}
		})
	}
}

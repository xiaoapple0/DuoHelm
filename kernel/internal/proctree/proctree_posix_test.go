//go:build linux || darwin

package proctree

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"
)

// recorder 记录 watchdog 想杀的进程组，测试里绝不对真实的 pgid 发信号。
type recorder struct{ killed []int }

func (r *recorder) kill(pgid int) error {
	r.killed = append(r.killed, pgid)
	return nil
}

func TestRunWatchdogProtocol(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		code   int
		killed []int
	}{
		{"武装后 disarm：静默退出，不发信号", "A123\nD\n", wdExitDisarmed, nil},
		{"武装后管道 EOF：向 -pgid 发 SIGKILL", "A123\n", wdExitFired, []int{123}},
		{"未武装就 EOF：不杀任何进程", "", wdExitUnarmed, nil},
		{"未武装就 disarm：静默退出", "D\n", wdExitDisarmed, nil},
		{"重新武装以最后一次为准", "A123\nA456\n", wdExitFired, []int{456}},
		{"没有换行的半截 arm 不算武装", "A123", wdExitUnarmed, nil},
		{"pgid=1 被拒绝（kill(-1) 会杀光当前用户的进程）", "A1\n", wdExitBadInit, nil},
		{"pgid=0 被拒绝", "A0\n", wdExitBadInit, nil},
		{"负数 pgid 被拒绝", "A-5\n", wdExitBadInit, nil},
		{"非数字 pgid 被拒绝", "Aabc\n", wdExitBadInit, nil},
		{"非法 arm 之后 EOF 也不杀进程", "A123\nA1\n", wdExitBadInit, nil},
		{"未知行被忽略，武装状态不变", "A123\nX\n", wdExitFired, []int{123}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rec recorder
			code := runWatchdog(strings.NewReader(tc.input), rec.kill)
			if code != tc.code {
				t.Errorf("退出码 = %d，期望 %d", code, tc.code)
			}
			if len(rec.killed) != len(tc.killed) || (len(tc.killed) > 0 && rec.killed[0] != tc.killed[0]) {
				t.Errorf("被杀的进程组 = %v，期望 %v", rec.killed, tc.killed)
			}
		})
	}
}

// 正常停用后 watchdog 必须静默退出（disarm 退出码 0，没有向原 pgid 发信号）。
func TestTerminateDisarmsWatchdog(t *testing.T) {
	f := newFixture(t)
	p, _ := f.startPlugin(context.Background(), modeGraceful)
	if err := p.Terminate(time.Second); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	select {
	case <-p.tree.wd.exited:
	default:
		t.Fatal("Terminate 返回时 watchdog 应当已经退出")
	}
	if got := p.tree.wd.code; got != wdExitDisarmed {
		t.Fatalf("watchdog 退出码 = %d，期望 %d（静默退出）；%d 表示它向进程组发了 SIGKILL", got, wdExitDisarmed, wdExitFired)
	}
}

// 直接子进程自行退出且进程组已空时，不必等调用方 Terminate，watchdog 就应已解除武装，避免 pgid 复用后的误杀窗口。
func TestEmptyGroupAfterLeaderExitDisarmsWatchdog(t *testing.T) {
	f := newFixture(t)
	p, _ := f.startPlugin(context.Background(), modeBare)
	if err := p.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	select {
	case <-p.tree.releasedCh():
	case <-time.After(10 * time.Second):
		t.Fatal("进程组已空，watchdog 应当自动解除武装")
	}
	if got := p.tree.wd.code; got != wdExitDisarmed {
		t.Fatalf("watchdog 退出码 = %d，期望 %d", got, wdExitDisarmed)
	}
	if err := p.Terminate(time.Second); err != nil {
		t.Fatalf("释放后再 Terminate 应当幂等返回 nil: %v", err)
	}
}

func TestStartRejectsConflictingSysProcAttr(t *testing.T) {
	f := newFixture(t)
	for name, attr := range map[string]*syscall.SysProcAttr{
		"Setsid":     {Setsid: true},
		"Pgid":       {Setpgid: true, Pgid: 12345},
		"Foreground": {Foreground: true},
		"Setctty":    {Setctty: true},
	} {
		cmd := helperCmd("exit0", f.dir, "", "")
		cmd.SysProcAttr = attr
		if _, err := Start(context.Background(), cmd); err == nil {
			t.Errorf("%s：与受管进程组冲突的 SysProcAttr 应当报错", name)
		}
		if cmd.Process != nil {
			t.Errorf("%s：报错时不应启动进程", name)
		}
	}
}

// 僵尸成员不算“残留”：已退出、只是等待被回收的进程组视为已空；有活成员则不是。
func TestGroupOnlyZombies(t *testing.T) {
	f := newFixture(t)

	exited := helperCmd("exit0", f.dir, "", "")
	exited.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := exited.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			_ = exited.Wait()
		}
	})
	pid := exited.Process.Pid
	deadline := time.Now().Add(readyTimeout)
	for !isZombie(pid) {
		if time.Now().After(deadline) {
			t.Fatal("子进程没有变成僵尸")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !groupOnlyZombies(pid) {
		t.Error("进程组里只有一个僵尸，groupOnlyZombies 应为 true")
	}
	if err := exited.Wait(); err != nil {
		t.Fatal(err)
	}
	reaped = true
	if err := syscall.Kill(-pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("回收之后进程组应当不存在，kill(-pgid, 0) = %v", err)
	}

	live := helperCmd("sleeper", f.dir, "", "")
	live.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := live.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = live.Process.Kill()
		_ = live.Wait()
	})
	f.loadRefs("sleeper")
	if groupOnlyZombies(live.Process.Pid) {
		t.Error("进程组里有活成员，groupOnlyZombies 应为 false")
	}
}

// 没有合法 pgid（0 或 1）时，任何路径都不得向进程组发信号：kill(0, SIGKILL) 会杀掉内核自己的整个进程组，
// kill(-1, sig) 会杀光当前用户的进程。这正是 attach 拒绝 pid <= 1 之后 Start 的清理路径 tr.kill() 会走到的状态。
// 注意：本测试替换包级变量 sysKill，因此本包的测试不得使用 t.Parallel。
func TestInvalidPgidNeverSignals(t *testing.T) {
	var calls [][2]int
	orig := sysKill
	sysKill = func(pid int, sig syscall.Signal) error {
		calls = append(calls, [2]int{pid, int(sig)})
		return nil
	}
	t.Cleanup(func() { sysKill = orig })

	for _, pgid := range []int{0, 1, -3} {
		tr := &tree{lifecycle: newLifecycle(), pgid: pgid}
		if err := tr.attach(pgid); err == nil {
			t.Errorf("attach(%d) 应当被拒绝", pgid)
		}
		tr.kill()
		if tr.signalGroup(syscall.SIGTERM) {
			t.Errorf("pgid=%d：signalGroup 不应报告进程组存在", pgid)
		}
		if tr.groupAlive() {
			t.Errorf("pgid=%d：groupAlive 应为 false", pgid)
		}
		tr.leaderExited() // 若越过守卫会走到 release，而这里的 watchdog 是 nil，会直接 panic
		if tr.isReleased() {
			t.Errorf("pgid=%d：leaderExited 不应释放一个从未武装的树", pgid)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("pgid <= 1 时不应发出任何信号，实际发出 %v", calls)
	}
}

// 另一条路径（leaderExited）已把 released 置位、但 disarm 还没完成时，Terminate 必须等它完成再返回 nil，
// 否则调用方可能在 watchdog 仍武装时就退出，让它向已被复用的 pgid 发 SIGKILL。
func TestTerminateWaitsForInFlightRelease(t *testing.T) {
	tr := &tree{lifecycle: newLifecycle(), released: true} // 模拟 release 进行到一半
	result := make(chan error, 1)
	go func() { result <- tr.terminate(0, nil) }()

	select {
	case err := <-result:
		t.Fatalf("release 尚未完成，terminate 不应返回（实际返回 %v）", err)
	case <-time.After(300 * time.Millisecond):
	}
	tr.markReleased()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("release 完成后 terminate 应返回 nil: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("release 完成后 terminate 仍然阻塞")
	}
}

// 端到端：直接子进程自行退出（进程组已空，leaderExited 随即 release）的同时调用 Terminate，
// 返回 nil 时 watchdog 必须已经退出。多跑几轮以覆盖两条路径交错的时序。
func TestTerminateAfterLeaderExitWaitsForWatchdog(t *testing.T) {
	for i := 0; i < 8; i++ {
		f := newFixture(t)
		p, _ := f.startPlugin(context.Background(), modeBare)
		if err := p.Wait(); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if err := p.Terminate(time.Second); err != nil {
			t.Fatalf("Terminate: %v", err)
		}
		select {
		case <-p.tree.wd.exited:
		default:
			t.Fatalf("第 %d 轮：Terminate 返回 nil 时 watchdog 应当已经退出", i)
		}
		if got := p.tree.wd.code; got != wdExitDisarmed {
			t.Fatalf("第 %d 轮：watchdog 退出码 = %d，期望 %d", i, got, wdExitDisarmed)
		}
	}
}

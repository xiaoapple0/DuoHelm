package proctree

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 测试用的等待上限：正常情况下毫秒到秒级完成，宽松的上限只用来在失败时不挂死（CI 机器可能很慢）。
const (
	readyTimeout = 30 * time.Second
	deadTimeout  = 15 * time.Second
)

// fixture 是一次测试的沙箱、交换目录与被测进程引用。
type fixture struct {
	t    *testing.T
	sb   *testsandbox.Sandbox
	dir  string
	refs map[string]procRef
	pids map[string]int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	sb := testsandbox.New(t)
	dir, err := os.MkdirTemp(sb.Tmp, "pt")
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, sb: sb, dir: dir, refs: map[string]procRef{}, pids: map[string]int{}}
}

func (f *fixture) path(name string) string { return filepath.Join(f.dir, name) }

func (f *fixture) waitFile(name string) {
	f.t.Helper()
	deadline := time.Now().Add(readyTimeout)
	for time.Now().Before(deadline) {
		if fileExists(f.path(name)) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Fatalf("等不到 %s", name)
}

// loadRefs 读取各辅助进程登记的 pid 并立刻打开引用（Windows 上是进程句柄），测试结束时无条件强杀并关闭，
// 即使断言失败也不会留下孤儿进程。
func (f *fixture) loadRefs(names ...string) {
	f.t.Helper()
	for _, name := range names {
		f.waitFile(name + ".pid")
		b, err := os.ReadFile(f.path(name + ".pid"))
		if err != nil {
			f.t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			f.t.Fatalf("%s.pid 内容非法 %q: %v", name, b, err)
		}
		ref, err := openRef(pid)
		if err != nil {
			f.t.Fatalf("打开 %s (pid %d) 失败: %v", name, pid, err)
		}
		f.refs[name] = ref
		f.pids[name] = pid
		f.t.Cleanup(func() {
			ref.kill()
			ref.close()
		})
	}
}

func (f *fixture) names() []string {
	names := make([]string, 0, len(f.refs))
	for n := range f.refs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (f *fixture) requireAllAlive() {
	f.t.Helper()
	for _, n := range f.names() {
		if !f.refs[n].alive() {
			f.t.Fatalf("前置条件不成立：%s 应当还活着", n)
		}
	}
}

// survivors 等待至多 timeout，返回此后仍然存活的进程名（空表示零残留）。
func (f *fixture) survivors(timeout time.Duration) []string {
	f.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var alive []string
		for _, n := range f.names() {
			if f.refs[n].alive() {
				alive = append(alive, n)
			}
		}
		if len(alive) == 0 || !time.Now().Before(deadline) {
			return alive
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fixture) requireNoResidue(when string) {
	f.t.Helper()
	if alive := f.survivors(deadTimeout); len(alive) > 0 {
		f.t.Fatalf("%s后仍有残留进程: %v", when, alive)
	}
}

// startPlugin 经 proctree.Start 启动插件辅助进程并等它就绪（孙进程已登记）。
func (f *fixture) startPlugin(ctx context.Context, mode string) (*Process, io.WriteCloser) {
	f.t.Helper()
	cmd := helperCmd("plugin", f.dir, mode, "")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		f.t.Fatal(err)
	}
	p, err := Start(ctx, cmd)
	if err != nil {
		f.t.Fatalf("Start: %v", err)
	}
	f.t.Cleanup(func() { _ = p.Terminate(0) })
	f.waitFile("plugin.ready")
	if mode == modeBare {
		f.loadRefs("plugin")
	} else {
		f.loadRefs("plugin", "stubborn", "sleeper")
	}
	if mode == modeExit7 || mode == modeBare { // 引用已登记，放行这两种会自行退出的插件
		if err := os.WriteFile(f.path("plugin.go"), nil, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	return p, stdin
}

func TestTerminateGraceful(t *testing.T) {
	f := newFixture(t)
	p, stdin := f.startPlugin(context.Background(), modeGraceful)
	f.requireAllAlive()
	if p.PID() != f.pids["plugin"] {
		t.Fatalf("PID()=%d，与插件自己登记的 pid 不一致", p.PID())
	}

	// 应用层请求退出（Windows 上这是主路径；POSIX 上与 SIGTERM 并行，谁先到谁生效）。
	_, _ = io.WriteString(stdin, "shutdown\n")
	const grace = 1500 * time.Millisecond
	start := time.Now()
	if err := p.Terminate(grace); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	elapsed := time.Since(start)
	f.requireNoResidue("Terminate")

	if err := p.Wait(); err != nil {
		t.Fatalf("优雅退出的插件 Wait 应返回 nil，实际: %v", err)
	}
	if runtime.GOOS != "windows" {
		// POSIX：SIGTERM 发给了整个进程组，stubborn 忽略它，所以必须等满宽限后才被 SIGKILL。
		for _, name := range []string{"stubborn.term", "sleeper.term"} {
			if !fileExists(f.path(name)) {
				t.Errorf("%s 不存在：SIGTERM 没有到达整个进程组", name)
			}
		}
		if elapsed < grace-50*time.Millisecond {
			t.Errorf("stubborn 忽略 SIGTERM，Terminate 应当等满宽限 %v，实际 %v", grace, elapsed)
		}
	}
	if err := p.Terminate(grace); err != nil {
		t.Fatalf("重复 Terminate 应当幂等返回 nil: %v", err)
	}
}

func TestTerminateForceKillsUnresponsiveTree(t *testing.T) {
	f := newFixture(t)
	p, _ := f.startPlugin(context.Background(), modeHang)
	f.requireAllAlive()

	const grace = 300 * time.Millisecond
	start := time.Now()
	if err := p.Terminate(grace); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if elapsed := time.Since(start); elapsed < grace-50*time.Millisecond {
		t.Errorf("插件与孙进程都不响应，Terminate 应当等满宽限 %v，实际 %v", grace, elapsed)
	}
	f.requireNoResidue("超时强杀")
	if err := p.Wait(); err == nil {
		t.Error("被强杀的插件 Wait 应返回错误")
	}
}

func TestTerminateZeroGraceKillsImmediately(t *testing.T) {
	for _, grace := range []time.Duration{0, -time.Second} {
		t.Run(grace.String(), func(t *testing.T) {
			f := newFixture(t)
			p, _ := f.startPlugin(context.Background(), modeGraceful)
			f.requireAllAlive()
			start := time.Now()
			if err := p.Terminate(grace); err != nil {
				t.Fatalf("Terminate: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Errorf("grace<=0 应当立即强杀，实际耗时 %v", elapsed)
			}
			f.requireNoResidue("Terminate(0)")
			if fileExists(f.path("sleeper.term")) {
				t.Error("grace<=0 不应先发送优雅退出信号")
			}
		})
	}
}

// 插件自己退出后，它派生的孙进程不会被 Wait 回收（契约），必须由 Terminate 清理。
func TestWaitReportsExitAndTerminateCleansLeftovers(t *testing.T) {
	f := newFixture(t)
	p, _ := f.startPlugin(context.Background(), modeExit7)

	err := p.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 7 {
		t.Fatalf("Wait 应返回退出码 7 的 *exec.ExitError，实际: %v", err)
	}
	if alive := f.survivors(0); len(alive) != 2 {
		t.Fatalf("Wait 不回收子孙：stubborn 与 sleeper 应仍在运行，实际存活 %v", alive)
	}
	if err := p.Terminate(0); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	f.requireNoResidue("插件自行退出后的 Terminate")
}

func TestContextCancelKillsTree(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, _ := f.startPlugin(ctx, modeHang)
	f.requireAllAlive()

	cancel()
	f.requireNoResidue("ctx 取消")
	if err := p.Wait(); err == nil {
		t.Error("ctx 取消后插件被强杀，Wait 应返回错误")
	}
	if err := p.Terminate(time.Second); err != nil {
		t.Fatalf("ctx 取消后再 Terminate 应当幂等返回 nil: %v", err)
	}
}

// 模拟“内核被强杀 / 崩溃”：内核辅助进程经 proctree 启动插件，被杀后整棵树必须自己消失，没有任何人调用 Terminate。
func TestKernelDeathLeavesNoResidue(t *testing.T) {
	cases := []struct{ name, action string }{
		{"killed", "wait"}, // 对内核进程调用 Kill：POSIX 是 SIGKILL，Windows 是 TerminateProcess
		{"os.Exit", "exit"},
		{"panic", "panic"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			kernel, err := f.sb.Start(helperCmd("kernel", f.dir, modeGraceful, tc.action))
			if err != nil {
				t.Fatal(err)
			}
			f.waitFile("kernel.ready")
			f.loadRefs("plugin", "stubborn", "sleeper")
			f.requireAllAlive()

			if tc.action == "wait" {
				if err := kernel.Cmd.Process.Kill(); err != nil {
					t.Fatalf("杀内核: %v", err)
				}
			}
			if tc.action != "wait" { // 让内核辅助进程在引用都登记好之后才自行退出
				if err := os.WriteFile(f.path("kernel.go"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			<-kernel.Done()
			f.requireNoResidue("内核" + tc.name)
		})
	}
}

func TestStartValidation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var nilCtx context.Context
	if _, err := Start(nilCtx, helperCmd("exit0", f.dir, "", "")); err == nil {
		t.Error("nil ctx 应当报错")
	}
	if _, err := Start(ctx, nil); err == nil {
		t.Error("nil cmd 应当报错")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	cmd := helperCmd("exit0", f.dir, "", "")
	if _, err := Start(cancelled, cmd); !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的 ctx 应返回 context.Canceled，实际: %v", err)
	}
	if cmd.Process != nil {
		t.Error("ctx 已取消时不应启动进程")
	}

	started := helperCmd("exit0", f.dir, "", "")
	if err := started.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = started.Wait() })
	if _, err := Start(ctx, started); err == nil {
		t.Error("已经启动的 cmd 应当报错")
	}

	missing := exec.Command(filepath.Join(f.dir, "no-such-binary"))
	if _, err := Start(ctx, missing); err == nil {
		t.Error("可执行文件不存在应当报错")
	}
}

// Start 不得改动调用方传入的 SysProcAttr（它可能被多个 cmd 共享）：受管字段加在一份拷贝上。
func TestStartDoesNotMutateCallerSysProcAttr(t *testing.T) {
	f := newFixture(t)
	attr := &syscall.SysProcAttr{}
	cmd := helperCmd("exit0", f.dir, "", "")
	cmd.SysProcAttr = attr
	p, err := Start(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Terminate(0) })
	if !reflect.DeepEqual(*attr, syscall.SysProcAttr{}) {
		t.Errorf("调用方的 SysProcAttr 被改动: %+v", *attr)
	}
	if err := p.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

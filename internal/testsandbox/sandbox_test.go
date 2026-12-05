package testsandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain 兼作辅助子进程：测试用 TESTSANDBOX_HELPER 让本测试二进制自己充当“继承环境的子进程”。
func TestMain(m *testing.M) {
	switch os.Getenv("TESTSANDBOX_HELPER") {
	case "env":
		home, _ := os.UserHomeDir()
		cfg, _ := os.UserConfigDir()
		fmt.Printf("%s\n%s\n%s\n", home, cfg, os.Getenv("HTTP_PROXY"))
		os.Exit(0)
	case "sleep":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeTB 让测试能驱动沙箱的清理阶段，并观察它报告的失败，而不让外层测试真的失败。
// 环境变量由它自己还原，这样 runCleanups 之后就能断言“已还原”。
type fakeTB struct {
	t        *testing.T
	cleanups []func()
	errors   []string
	restores []func()
}

func (f *fakeTB) Helper()           {}
func (f *fakeTB) TempDir() string   { return f.t.TempDir() }
func (f *fakeTB) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }
func (f *fakeTB) Errorf(format string, args ...any) {
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}
func (f *fakeTB) Fatalf(format string, args ...any) { f.t.Fatalf(format, args...) }
func (f *fakeTB) Setenv(key, value string) {
	old, had := os.LookupEnv(key)
	f.restores = append(f.restores, func() {
		if had {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
	if err := os.Setenv(key, value); err != nil {
		f.t.Fatalf("Setenv: %v", err)
	}
}

// runCleanups 按 LIFO 运行清理，再还原环境变量，与 testing.T 的顺序一致。
func (f *fakeTB) runCleanups() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
	f.cleanups = nil
	for i := len(f.restores) - 1; i >= 0; i-- {
		f.restores[i]()
	}
	f.restores = nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// fakeHost 把进程环境指向一个“宿主”目录，模拟开发者真实的 HOME 等，并返回它。
func fakeHost(t *testing.T) string {
	t.Helper()
	host := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "APPDATA", "LOCALAPPDATA", "TMPDIR", "TMP", "TEMP"} {
		t.Setenv(k, filepath.Join(host, k))
	}
	return host
}

// 沙箱内读取到的用户目录必须落在沙箱根目录内，往里写的文件不得出现在“宿主”目录。
func TestSandboxRedirectsUserDirs(t *testing.T) {
	host := fakeHost(t)
	fb := &fakeTB{t: t}
	sb := newSandbox(fb, time.Second)
	defer fb.runCleanups()

	dirs := map[string]func() (string, error){
		"UserHomeDir":   os.UserHomeDir,
		"UserConfigDir": os.UserConfigDir,
		"UserCacheDir":  os.UserCacheDir,
		"TempDir":       func() (string, error) { return os.TempDir(), nil },
	}
	for name, get := range dirs {
		dir, err := get()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !within(sb.Root, dir) {
			t.Errorf("%s = %q，不在沙箱根目录 %q 内", name, dir, sb.Root)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "probe.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	entries, err := os.ReadDir(host)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("“宿主”目录 %s 被写入了 %d 项内容", host, len(entries))
	}
}

// 子进程继承沙箱化的环境：用本测试二进制自己当子进程，打印它看到的目录。
func TestSandboxChildInheritsEnvironment(t *testing.T) {
	fakeHost(t)
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")
	fb := &fakeTB{t: t}
	sb := newSandbox(fb, time.Second)
	defer fb.runCleanups()

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "TESTSANDBOX_HELPER=env")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("运行辅助子进程失败: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n")
	if len(lines) < 2 {
		t.Fatalf("辅助子进程输出异常: %q", out)
	}
	if lines[0] != sb.Home {
		t.Errorf("子进程看到的 HOME = %q, 期望 %q", lines[0], sb.Home)
	}
	if !within(sb.Root, lines[1]) {
		t.Errorf("子进程看到的配置目录 %q 不在沙箱内", lines[1])
	}
	if len(lines) > 2 && lines[2] != "" {
		t.Errorf("子进程仍继承了代理 HTTP_PROXY=%q", lines[2])
	}
}

func TestSandboxClearsProxyGitAndProjectEnv(t *testing.T) {
	fakeHost(t)
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")
	t.Setenv("https_proxy", "http://proxy.invalid:3128")
	t.Setenv("GIT_DIR", "/somewhere/else/.git")
	t.Setenv("DUOHELM_FOO", "leak")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	fb := &fakeTB{t: t}
	newSandbox(fb, time.Second)

	for _, k := range []string{"HTTP_PROXY", "https_proxy", "GIT_DIR", "DUOHELM_FOO", "SSH_AUTH_SOCK"} {
		if v, ok := os.LookupEnv(k); ok {
			t.Errorf("沙箱内 %s 仍被设置为 %q", k, v)
		}
	}
	if got := os.Getenv("GIT_CONFIG_NOSYSTEM"); got != "1" {
		t.Errorf("GIT_CONFIG_NOSYSTEM = %q, 期望 1", got)
	}

	fb.runCleanups()
	if got := os.Getenv("DUOHELM_FOO"); got != "leak" {
		t.Errorf("清理后 DUOHELM_FOO = %q, 期望还原为 leak", got)
	}
	if got := os.Getenv("HTTP_PROXY"); got != "http://proxy.invalid:3128" {
		t.Errorf("清理后 HTTP_PROXY = %q, 期望还原", got)
	}
}

// 后台任务响应取消：清理后必须已退出且不报错。
func TestSandboxWaitsForBackgroundTasks(t *testing.T) {
	fakeHost(t)
	fb := &fakeTB{t: t}
	sb := newSandbox(fb, 2*time.Second)

	exited := make(chan struct{})
	sb.Go("well-behaved", func(ctx context.Context) {
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // 收尾需要一点时间，清理必须等它
		close(exited)
	})
	fb.runCleanups()

	select {
	case <-exited:
	default:
		t.Error("清理返回时后台任务尚未退出，沙箱没有等待它")
	}
	if len(fb.errors) != 0 {
		t.Errorf("正常退出的任务不应产生报告: %v", fb.errors)
	}
}

// 不响应取消的后台任务必须被报告，而不是静默放过。
func TestSandboxReportsStuckBackgroundTask(t *testing.T) {
	fakeHost(t)
	fb := &fakeTB{t: t}
	sb := newSandbox(fb, 100*time.Millisecond)

	release := make(chan struct{})
	t.Cleanup(func() { close(release) }) // 让这个故意卡住的 goroutine 在本测试结束时退出
	sb.Go("stuck", func(ctx context.Context) { <-release })
	fb.runCleanups()

	if len(fb.errors) != 1 || !strings.Contains(fb.errors[0], `"stuck"`) {
		t.Errorf("期望恰好一条关于 stuck 任务的报告, 实际 %v", fb.errors)
	}
}

// 清理时仍在运行的子进程会被终止并回收。
func TestSandboxReapsRunningProcess(t *testing.T) {
	fakeHost(t)
	fb := &fakeTB{t: t}
	sb := newSandbox(fb, 5*time.Second)

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "TESTSANDBOX_HELPER=sleep")
	p, err := sb.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	fb.runCleanups()

	select {
	case <-p.Done():
	default:
		t.Fatal("清理返回时子进程尚未被回收")
	}
	if cmd.ProcessState == nil {
		t.Error("子进程没有被 Wait 回收（ProcessState 为 nil）")
	}
	if len(fb.errors) != 0 {
		t.Errorf("清理不应报告错误: %v", fb.errors)
	}
}

// 已自行退出的子进程：Wait 返回其结果，清理不报错。
func TestSandboxProcWaitReturnsResult(t *testing.T) {
	fakeHost(t)
	fb := &fakeTB{t: t}
	sb := newSandbox(fb, time.Second)
	defer fb.runCleanups()

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "TESTSANDBOX_HELPER=env")
	p, err := sb.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil {
		t.Errorf("Wait() = %v, 期望 nil", err)
	}
}

// New 本身依赖 t.Setenv：并行测试里使用必须失败，而不是悄悄串用环境。
func TestNewPanicsInParallelTest(t *testing.T) {
	t.Run("parallel", func(t *testing.T) {
		t.Parallel()
		defer func() {
			if recover() == nil {
				t.Error("并行测试里调用 New 应当 panic")
			}
		}()
		New(t)
	})
}

// 真实的 *testing.T 满足 TB，并且 New 能在真实测试里完成一次完整往返。
func TestNewWithRealT(t *testing.T) {
	sb := New(t)
	if home, _ := os.UserHomeDir(); home != sb.Home {
		t.Errorf("UserHomeDir = %q, 期望 %q", home, sb.Home)
	}
}

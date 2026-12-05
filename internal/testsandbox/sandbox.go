// Package testsandbox 为 Go 测试提供零污染沙箱：把进程的用户目录与临时目录整体重定向到
// 测试私有的临时目录，清理代理、Git 与 DuoHelm 自身的环境变量，并检查测试启动的后台任务与
// 子进程在测试结束前确实退出。
//
// 范围与限制：
//   - 沙箱通过修改本进程的环境变量生效，因此只约束“读环境变量决定路径”的代码（os.UserHomeDir、
//     os.UserConfigDir、os.UserCacheDir、os.TempDir 及继承环境的子进程）。直接写死绝对路径或
//     用系统调用取得真实用户目录的代码不受约束。
//   - 修改环境变量是进程级的，所以 New 的测试不能使用 t.Parallel（New 在并行测试里会 panic）。
//   - 网络隔离不在这里：见 internal/netguard，它只约束使用受控拨号入口的项目网络客户端。
package testsandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// TB 是沙箱需要的 testing.TB 子集，*testing.T 与 *testing.B 都满足它。
// 单独声明为接口，是为了能用替身验证“泄漏会被报告”这类失败路径。
type TB interface {
	Helper()
	Cleanup(func())
	TempDir() string
	Setenv(key, value string)
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// defaultGrace 是清理阶段等待后台任务与子进程退出的上限。
const defaultGrace = 10 * time.Second

// sentinelEnv 只用来触发 testing 的并行检查：对并行测试调用 t.Setenv 会 panic，
// 避免有人在并行测试里使用沙箱，导致环境变量在测试之间互相串用。
const sentinelEnv = "TESTSANDBOX_ACTIVE"

// 这些变量会改变网络出口或把外部凭证带进测试，必须清除。
var clearedNames = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY",
	"SSH_AUTH_SOCK", "SSH_AGENT_PID",
}

// 以这些前缀（不区分大小写）开头的变量会被清除：Git 的 GIT_DIR、GIT_WORK_TREE 等会让测试
// 操作别的仓库；DUOHELM_ 开头的是本项目自己的配置，不应从开发者的 shell 泄入测试。
// 名称不以 TESTSANDBOX_ 开头，所以沙箱自己的哨兵与测试辅助变量不受影响。
var clearedPrefixes = []string{"GIT_", "DUOHELM_"}

// Sandbox 是一次测试的零污染环境。目录字段都在 Root 之下。
type Sandbox struct {
	Root         string // 沙箱根目录（t.TempDir）
	Home         string // HOME / USERPROFILE
	ConfigHome   string // XDG_CONFIG_HOME
	DataHome     string // XDG_DATA_HOME
	CacheHome    string // XDG_CACHE_HOME
	StateHome    string // XDG_STATE_HOME
	AppData      string // APPDATA
	LocalAppData string // LOCALAPPDATA
	Tmp          string // TMPDIR / TMP / TEMP

	t      TB
	grace  time.Duration
	ctx    context.Context
	cancel context.CancelFunc

	mu    sync.Mutex
	tasks []*task
	procs []*Proc
}

type task struct {
	name string
	done chan struct{}
}

// New 创建沙箱并在测试结束时清理：先取消后台任务并等待其退出，再终止并回收子进程，
// 最后才还原环境变量、删除目录。
func New(t TB) *Sandbox {
	t.Helper()
	return newSandbox(t, defaultGrace)
}

func newSandbox(t TB, grace time.Duration) *Sandbox {
	t.Helper()
	t.Setenv(sentinelEnv, "1")

	root := t.TempDir()
	s := &Sandbox{
		Root:         root,
		Home:         filepath.Join(root, "home"),
		ConfigHome:   filepath.Join(root, "xdg", "config"),
		DataHome:     filepath.Join(root, "xdg", "data"),
		CacheHome:    filepath.Join(root, "xdg", "cache"),
		StateHome:    filepath.Join(root, "xdg", "state"),
		AppData:      filepath.Join(root, "appdata", "roaming"),
		LocalAppData: filepath.Join(root, "appdata", "local"),
		Tmp:          filepath.Join(root, "tmp"),
		t:            t,
		grace:        grace,
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())

	for _, d := range []string{s.Home, s.ConfigHome, s.DataHome, s.CacheHome, s.StateHome, s.AppData, s.LocalAppData, s.Tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("testsandbox: 创建沙箱目录 %s 失败: %v", d, err)
		}
	}

	// 先清除再设置：GIT_CONFIG_GLOBAL 等要在清除 GIT_ 前缀之后重新写入。
	s.clearEnv()
	for k, v := range map[string]string{
		"HOME":                s.Home,
		"USERPROFILE":         s.Home,
		"XDG_CONFIG_HOME":     s.ConfigHome,
		"XDG_DATA_HOME":       s.DataHome,
		"XDG_CACHE_HOME":      s.CacheHome,
		"XDG_STATE_HOME":      s.StateHome,
		"APPDATA":             s.AppData,
		"LOCALAPPDATA":        s.LocalAppData,
		"TMPDIR":              s.Tmp,
		"TMP":                 s.Tmp,
		"TEMP":                s.Tmp,
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_NOSYSTEM": "1",
	} {
		t.Setenv(k, v)
	}
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(s.Home)
		t.Setenv("HOMEDRIVE", vol)
		t.Setenv("HOMEPATH", strings.TrimPrefix(s.Home, vol))
	}

	t.Cleanup(s.shutdown)
	return s
}

// clearEnv 清除代理、凭证代理与带清除前缀的环境变量。清除经 t.Setenv 登记，测试结束时由测试框架还原。
func (s *Sandbox) clearEnv() {
	unset := func(name string) {
		s.t.Setenv(name, "")
		// 必须真正取消设置，而不是设为空串：空的 HTTP_PROXY 与未设置在多数库里等价，
		// 但 GIT_DIR="" 之类在 git 里会被当成一个（无效的）取值。
		if err := os.Unsetenv(name); err != nil {
			s.t.Fatalf("testsandbox: 取消设置 %s 失败: %v", name, err)
		}
	}
	for _, name := range clearedNames {
		unset(name)
		unset(strings.ToLower(name))
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name == "" { // Windows 的 "=C:=C:\\dir" 之类内部变量
			continue
		}
		upper := strings.ToUpper(name)
		for _, p := range clearedPrefixes {
			if strings.HasPrefix(upper, p) {
				unset(name)
				break
			}
		}
	}
}

// Go 在后台运行 fn。测试结束时沙箱取消 ctx 并等待 fn 返回；超过等待上限仍未返回，则报告测试失败。
// 因此 fn 必须响应 ctx 的取消。name 只用于错误信息。
func (s *Sandbox) Go(name string, fn func(ctx context.Context)) {
	tk := &task{name: name, done: make(chan struct{})}
	s.mu.Lock()
	s.tasks = append(s.tasks, tk)
	s.mu.Unlock()
	go func() {
		defer close(tk.done)
		fn(s.ctx)
	}()
}

// Proc 是由沙箱启动并跟踪的子进程。
type Proc struct {
	Cmd  *exec.Cmd
	done chan struct{}
	err  error
}

// Done 在子进程退出且已被回收后关闭。
func (p *Proc) Done() <-chan struct{} { return p.done }

// Wait 等待子进程退出并返回 cmd.Wait 的结果。不要再自己调用 cmd.Wait。
func (p *Proc) Wait() error {
	<-p.done
	return p.err
}

// Start 启动 cmd 并跟踪它。cmd.Env 为 nil 时继承当前（已沙箱化的）环境。
// 测试结束时仍在运行的子进程会被终止并回收；只终止这个进程本身，不终止它的子孙进程。
func (s *Sandbox) Start(cmd *exec.Cmd) (*Proc, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &Proc{Cmd: cmd, done: make(chan struct{})}
	s.mu.Lock()
	s.procs = append(s.procs, p)
	s.mu.Unlock()
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (s *Sandbox) shutdown() {
	s.t.Helper()
	s.cancel()

	s.mu.Lock()
	tasks, procs := s.tasks, s.procs
	s.mu.Unlock()

	for _, tk := range tasks {
		if !waitFor(tk.done, s.grace) {
			s.t.Errorf("testsandbox: 后台任务 %q 在取消后 %v 内仍未退出（必须响应 ctx 取消）", tk.name, s.grace)
		}
	}
	for _, p := range procs {
		select {
		case <-p.done:
			continue
		default:
		}
		_ = p.Cmd.Process.Kill()
		if !waitFor(p.done, s.grace) {
			s.t.Errorf("testsandbox: 子进程 %v 被终止后 %v 内仍未被回收", p.Cmd.Args, s.grace)
		}
	}
}

func waitFor(ch <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

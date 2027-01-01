package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	"github.com/xiaoapple0/duohelm/internal/testproc"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// manifestFor 返回一份合法的最小清单：id 由调用方指定，平台覆盖三大系统，不声明任何权限。
func manifestFor(id string) string {
	return `[plugin]
id = "` + id + `"
name = "测试插件"
version = "0.1.0"
kind = "infrastructure"
tier = 2
contracts = ["duohelm.plugin.v1 ^1.0"]
runtime = "python"
entrypoint = "no_such_module"
requires-python = ">=3.11"

[platform]
native = ["windows", "macos", "linux"]
gateway = false

[permissions]
network = []
secrets = []
config = []
`
}

func writePlugin(t *testing.T, root, name, manifestText string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if manifestText != "" {
		if err := os.WriteFile(filepath.Join(dir, "duohelm.toml"), []byte(manifestText), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestParseDaemonArgs(t *testing.T) {
	cfg, err := parseDaemonArgs([]string{"--plugins-dir", "p", "--runtime-dir", "r"})
	if err != nil {
		t.Fatalf("合法参数被拒绝: %v", err)
	}
	if cfg.PluginsDir != "p" || cfg.RuntimeDir != "r" {
		t.Errorf("解析结果 = %+v", cfg)
	}
	if cfg, err = parseDaemonArgs([]string{"--plugins-dir=p"}); err != nil || cfg.RuntimeDir != "" || cfg.DataDir != "" {
		t.Errorf("--runtime-dir 与 --data-dir 可省略: cfg=%+v err=%v", cfg, err)
	}
	if cfg.SecretsBackend != "none" || cfg.SecretsPassphraseFile != "" {
		t.Errorf("--secrets-backend 默认 none、无口令文件: %+v", cfg)
	}
	cfg, err = parseDaemonArgs([]string{"--plugins-dir", "p", "--data-dir", "d", "--secrets-backend", "file", "--secrets-passphrase-file", "pw"})
	if err != nil || cfg.DataDir != "d" || cfg.SecretsBackend != "file" || cfg.SecretsPassphraseFile != "pw" {
		t.Errorf("新参数解析结果 = %+v err=%v", cfg, err)
	}
	cfg, err = parseDaemonArgs([]string{"--plugins-dir", "p", "--secrets-backend", "file", "--secrets-deferred-unlock"})
	if err != nil || !cfg.SecretsDeferredUnlock || cfg.SecretsPassphraseFile != "" || cfg.SecretsBackend != "file" {
		t.Errorf("file + --secrets-deferred-unlock 应被接受: cfg=%+v err=%v", cfg, err)
	}
	if cfg, err = parseDaemonArgs([]string{"--plugins-dir", "p", "--secrets-backend", "file", "--secrets-passphrase-file", "pw"}); err != nil || cfg.SecretsDeferredUnlock {
		t.Errorf("延迟解锁默认关闭: cfg=%+v err=%v", cfg, err)
	}
	if cfg, err = parseDaemonArgs([]string{"--plugins-dir", "p", "--secrets-backend", "keyring"}); err != nil || cfg.SecretsBackend != "keyring" {
		t.Errorf("keyring 后端不需要口令文件: cfg=%+v err=%v", cfg, err)
	}

	bad := map[string][]string{
		"缺 --plugins-dir":        nil,
		"--plugins-dir 为空白":      {"--plugins-dir", "  "},
		"未知参数":                   {"--plugins-dir", "p", "--bogus"},
		"多余位置参数":                 {"--plugins-dir", "p", "extra"},
		"显式给出的 --runtime-dir 为空": {"--plugins-dir", "p", "--runtime-dir", ""},
		"--runtime-dir 为空白":      {"--plugins-dir", "p", "--runtime-dir", " "},
		"--plugins-dir 缺值":       {"--plugins-dir"},
		"显式给出的 --data-dir 为空":    {"--plugins-dir", "p", "--data-dir", ""},
		"--data-dir 为空白":         {"--plugins-dir", "p", "--data-dir", " 	"},
		"未知的密钥库后端":               {"--plugins-dir", "p", "--secrets-backend", "vault"},
		"显式给出的密钥库后端为空":           {"--plugins-dir", "p", "--secrets-backend", ""},
		"后端取值区分大小写":              {"--plugins-dir", "p", "--secrets-backend", "File", "--secrets-passphrase-file", "pw"},
		"file 缺口令文件":             {"--plugins-dir", "p", "--secrets-backend", "file"},
		"file 的口令文件为空白":          {"--plugins-dir", "p", "--secrets-backend", "file", "--secrets-passphrase-file", " "},
		"none 不得给口令文件":           {"--plugins-dir", "p", "--secrets-passphrase-file", "pw"},
		"keyring 不得给口令文件":        {"--plugins-dir", "p", "--secrets-backend", "keyring", "--secrets-passphrase-file", "pw"},
		"none 给了空的口令文件":          {"--plugins-dir", "p", "--secrets-passphrase-file", ""},
		"延迟解锁不能用于 none":          {"--plugins-dir", "p", "--secrets-deferred-unlock"},
		"延迟解锁不能用于 keyring":       {"--plugins-dir", "p", "--secrets-backend", "keyring", "--secrets-deferred-unlock"},
		"延迟解锁与口令文件互斥":            {"--plugins-dir", "p", "--secrets-backend", "file", "--secrets-deferred-unlock", "--secrets-passphrase-file", "pw"},
		"延迟解锁与空口令文件也互斥":          {"--plugins-dir", "p", "--secrets-backend", "file", "--secrets-deferred-unlock", "--secrets-passphrase-file", ""},
		"显式关闭延迟解锁仍缺口令文件":         {"--plugins-dir", "p", "--secrets-backend", "file", "--secrets-deferred-unlock=false"},
	}
	for name, args := range bad {
		t.Run(name, func(t *testing.T) {
			_, err := parseDaemonArgs(args)
			var u *usageError
			if !errors.As(err, &u) {
				t.Errorf("parseDaemonArgs(%q) = %v，期望 usageError", args, err)
			}
		})
	}
}

// 参数合法但目录不存在或不是目录：运行期错误（退出码 1），且必须在启动任何插件之前失败。
func TestRunDaemonRejectsBadDirs(t *testing.T) {
	testsandbox.New(t) // 即便装配顺序出错也不会碰到宿主的用户目录
	root := t.TempDir()
	file := filepath.Join(root, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]string{
		"插件目录不存在":       {"daemon", "--plugins-dir", filepath.Join(root, "nope")},
		"插件目录是文件":       {"daemon", "--plugins-dir", file},
		"runtime 目录不存在": {"daemon", "--plugins-dir", root, "--runtime-dir", filepath.Join(root, "nope")},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := run(context.Background(), args, &stdout, &stderr)
			if err == nil {
				t.Fatal("期望返回错误")
			}
			var u *usageError
			if errors.As(err, &u) {
				t.Errorf("目录问题是运行期错误而不是用法错误: %v", err)
			}
			if stdout.Len() != 0 {
				t.Errorf("出错时 stdout 应为空: %q", stdout.String())
			}
		})
	}
}

func TestDiscoverPlugins(t *testing.T) {
	root := t.TempDir()
	a := writePlugin(t, root, "a", manifestFor("cn.test.a"))
	b := writePlugin(t, root, "b", manifestFor("cn.test.b"))
	writePlugin(t, root, ".hidden", manifestFor("cn.test.hidden")) // 以 . 开头：跳过
	writePlugin(t, root, "no-manifest", "")                        // 没有清单：不是插件
	writePlugin(t, root, "broken", "这不是 toml [[[")                 // 清单损坏：仍然交给 Start 去判 failed
	if err := os.WriteFile(filepath.Join(root, "stray.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	got, err := discoverPlugins(root, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{a, b, filepath.Join(root, "broken")}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("发现的插件 = %q，期望 %q", got, want)
	}
	if !strings.Contains(logs.String(), "no-manifest") {
		t.Errorf("没有清单的子目录应记一条警告: %q", logs.String())
	}
}

func TestDiscoverPluginsRejectsDuplicateID(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "one", manifestFor("cn.test.same"))
	writePlugin(t, root, "two", manifestFor("cn.test.same"))
	if _, err := discoverPlugins(root, discardLogger()); err == nil || !strings.Contains(err.Error(), "cn.test.same") {
		t.Fatalf("重复插件 ID 必须在启动前被拒绝并指出该 ID，实际: %v", err)
	}
}

// 悬空的符号链接 duohelm.toml 不是“没有清单”：manifest.Load 用 Lstat 拒绝符号链接，
// 这样的目录必须被发现并交给 Start 进入 failed，而不是被静默当作非插件目录跳过。
func TestDiscoverPluginsKeepsDanglingManifestSymlink(t *testing.T) {
	root := t.TempDir()
	dir := writePlugin(t, root, "dangling", "")
	if err := os.Symlink("no-such-target.toml", filepath.Join(dir, "duohelm.toml")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows 当前环境不能创建符号链接（需要开发者模式或管理员权限）：%v", err)
		}
		t.Fatalf("创建符号链接失败: %v", err)
	}
	got, err := discoverPlugins(root, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != dir {
		t.Fatalf("悬空符号链接清单的目录必须被发现（交给 Start 判 failed），实际 %q", got)
	}
}

// daemonHarness 在后台运行 runDaemon，ready 回调交出已装配好的组件（含 Manager 与控制 API 的状态）。
type daemonHarness struct {
	cancel context.CancelFunc
	mgr    *supervisor.Manager
	ready  daemonReady
	done   chan error
}

func startDaemon(t *testing.T, cfg daemonConfig) *daemonHarness {
	t.Helper()
	return startDaemonLogged(t, cfg, discardLogger())
}

// startDaemonLogged 与 startDaemon 相同，但用调用方给的 logger（测试用它捕获日志，断言 Token 不出现在日志里）。
func startDaemonLogged(t *testing.T, cfg daemonConfig, logger *slog.Logger) *daemonHarness {
	t.Helper()
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Join(t.TempDir(), "data") // 永远不落到默认的用户配置目录
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &daemonHarness{cancel: cancel, done: make(chan error, 1)}
	readyCh := make(chan daemonReady, 1)
	cfg.ready = func(r daemonReady) { readyCh <- r }
	go func() { h.done <- runDaemon(ctx, cfg, logger) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-h.done:
			h.done <- err // 还给调用方（若还要读）
		case <-time.After(60 * time.Second):
			t.Error("清理时 daemon 仍未退出")
		}
	})
	select {
	case h.ready = <-readyCh:
		h.mgr = h.ready.Manager
	case err := <-h.done:
		t.Fatalf("daemon 在就绪前就退出了: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("daemon 60 秒内没有进入就绪状态")
	}
	return h
}

// stop 取消 ctx（等价于收到停止信号）并等待 daemon 退出。
func (h *daemonHarness) stop(t *testing.T) error {
	t.Helper()
	h.cancel()
	select {
	case err := <-h.done:
		h.done <- err
		return err
	case <-time.After(60 * time.Second):
		t.Fatal("取消后 60 秒内 daemon 仍未退出")
		return nil
	}
}

func waitState(t *testing.T, mgr *supervisor.Manager, id string, want supervisor.State, d time.Duration) supervisor.Status {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		st := mgr.Statuses()[id]
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("插件 %q 在 %v 内没有进入 %s，当前 %+v", id, d, want, st)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// M1 的 daemon 不负责创建 .venv：缺环境的插件直接 failed（并指出 uv sync），清单损坏的插件也 failed，
// 两者都不影响 daemon 运行，也不影响停机。
func TestDaemonMissingEnvironmentFailsWithoutAutoCreate(t *testing.T) {
	testsandbox.New(t)
	root := t.TempDir()
	noVenv := writePlugin(t, root, "no-venv", manifestFor("cn.test.novenv"))
	writePlugin(t, root, "broken", "这不是 toml [[[")

	h := startDaemon(t, daemonConfig{PluginsDir: root, RuntimeDir: t.TempDir()})
	st := waitState(t, h.mgr, "no-venv", supervisor.StateFailed, 30*time.Second)
	if !strings.Contains(st.Reason, "uv sync") {
		t.Errorf("缺 .venv 的失败原因应指出 uv sync: %q", st.Reason)
	}
	waitState(t, h.mgr, "broken", supervisor.StateFailed, 30*time.Second)
	if _, err := os.Stat(filepath.Join(noVenv, ".venv")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("daemon 不得自动创建 .venv，Stat 结果: %v", err)
	}
	if err := h.stop(t); err != nil {
		t.Errorf("存在 failed 的插件时停机应成功: %v", err)
	}
}

func TestDaemonWithNoPluginsRunsUntilCancelled(t *testing.T) {
	testsandbox.New(t)
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir()})
	select {
	case err := <-h.done:
		t.Fatalf("没有插件时 daemon 也应保持运行，却退出了: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := h.stop(t); err != nil {
		t.Errorf("停机失败: %v", err)
	}
}

// 信号停机：ctx 取消（main 里由 SIGINT / SIGTERM 触发）后，必须停用全部插件并回收整棵进程树。
// 用真实的 sim-echo 插件（plugins/sim-echo，离线）：先等它 active 并记下进程，取消后断言状态 off 且进程已消失。
// 同时确认装配出来的 Manager 能按契约调用插件，停机后取得的连接失效。
// .venv 缺失时直接失败并给出准备命令，不跳过。
func TestDaemonStopsAllPluginsOnShutdown(t *testing.T) {
	pluginsDir, err := filepath.Abs("../../../plugins")
	if err != nil {
		t.Fatal(err)
	}
	py := filepath.Join(pluginsDir, "sim-echo", ".venv", "bin", "python")
	if runtime.GOOS == "windows" {
		py = filepath.Join(pluginsDir, "sim-echo", ".venv", "Scripts", "python.exe")
	}
	if _, err := os.Stat(py); err != nil {
		t.Fatalf("sim-echo 的 .venv 解释器不可用（%v）：请先执行 uv sync --frozen --directory plugins/sim-echo", err)
	}

	sb := testsandbox.New(t)
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1") // 不往仓库工作区里写 __pycache__
	h := startDaemon(t, daemonConfig{
		PluginsDir: pluginsDir,
		RuntimeDir: sb.Tmp,
		tune: func(o *supervisor.Options) {
			o.HandshakeTimeout = 30 * time.Second // 慢 CI 上冷启动解释器并导入 grpc 可能要数秒；30s 是清单允许的握手时限上限，再大会被截断
		},
	})

	const id = "sim-echo"
	st := waitState(t, h.mgr, id, supervisor.StateActive, 120*time.Second)
	pid := st.LauncherPID
	if pid <= 0 {
		t.Fatalf("active 的插件应有进程 pid: %+v", st)
	}
	launcher, err := testproc.Open(pid)
	if err != nil {
		t.Fatalf("登记插件进程 %d: %v", pid, err)
	}
	// 测试失败时兜底：这里只终止启动器，它的子孙由随后执行的 daemon 停机清理回收。
	t.Cleanup(func() {
		launcher.Kill()
		launcher.Close()
	})
	if now := h.mgr.Statuses()[id]; now.LauncherPID != pid {
		t.Fatalf("登记期间插件进程换了（%d → %d），引用可能指向别的进程", pid, now.LauncherPID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := h.mgr.WaitConn(ctx, "duohelm.echo.v1")
	if err != nil {
		t.Fatalf("WaitConn: %v", err)
	}
	echo := echov1.NewEchoServiceClient(conn)
	if resp, err := echo.Echo(ctx, &echov1.EchoRequest{Message: "daemon"}); err != nil || resp.GetMessage() != "daemon" {
		t.Fatalf("经 daemon 的 Manager 调用 Echo = %v, %v", resp, err)
	}

	if err := h.stop(t); err != nil {
		t.Fatalf("停机返回错误: %v", err)
	}
	for id, st := range h.mgr.Statuses() {
		if st.State != supervisor.StateOff {
			t.Errorf("停机后插件 %q 应为 off，实际 %+v", id, st)
		}
	}
	testproc.RequireGone(t, []*testproc.Ref{launcher}, 10*time.Second, func() string {
		return "停机后插件进程仍在运行：进程树没有被回收"
	})
	if _, err := echo.Echo(ctx, &echov1.EchoRequest{Message: "late"}); !errors.Is(err, supervisor.ErrPluginUnavailable) ||
		!errors.Is(conn.Err(), supervisor.ErrPluginUnavailable) {
		t.Errorf("停机后的连接应返回 ErrPluginUnavailable: Echo=%v Err=%v", err, conn.Err())
	}
}

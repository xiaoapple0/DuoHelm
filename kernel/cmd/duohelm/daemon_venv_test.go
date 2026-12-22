package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/pyenv"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// 本文件覆盖 daemon 的 --auto-setup-venv（Issue #87 P8.1b）：用“假 uv”（测试二进制重入）验证
// 参数解析、拉起前环境准备、失败只影响该插件、停用的插件不建环境、Stop 取消进行中的同步。全部离线，不碰真实 uv。

const (
	fakeUVEnv     = "DAEMON_TEST_FAKE_UV"   // 非空：本进程是假 uv
	fakeUVRecord  = "DAEMON_TEST_UV_RECORD" // 每次 sync 追加一行 JSON
	fakeUVFailTag = "FAKE_UV_FAIL"          // 插件目录内有该文件时 sync 失败
	fakeUVHangTag = "FAKE_UV_HANG"          // 插件目录内有该文件时 sync 挂起，直到被杀
)

type uvCall struct {
	Args []string `json:"args"`
	Env  string   `json:"env"` // UV_PROJECT_ENVIRONMENT
	// PythonDir、PyPref、PyDownloads 是 UV_PYTHON_INSTALL_DIR、UV_PYTHON_PREFERENCE、UV_PYTHON_DOWNLOADS。
	PythonDir, PyPref, PyDownloads string
}

func fakeUVMain(args []string) int {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("uv 0.13.9 (fake)")
		return 0
	}
	if len(args) == 0 || args[0] != "sync" {
		fmt.Fprintln(os.Stderr, "fake uv: 只支持 sync 与 --version")
		return 64
	}
	dir := ""
	for i, a := range args {
		if a == "--directory" && i+1 < len(args) {
			dir = args[i+1]
		}
	}
	envDir := os.Getenv("UV_PROJECT_ENVIRONMENT")
	if path := os.Getenv(fakeUVRecord); path != "" {
		line, _ := json.Marshal(uvCall{Args: args, Env: envDir, PythonDir: os.Getenv("UV_PYTHON_INSTALL_DIR"), PyPref: os.Getenv("UV_PYTHON_PREFERENCE"), PyDownloads: os.Getenv("UV_PYTHON_DOWNLOADS")})
		if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
	}
	if _, err := os.Stat(filepath.Join(dir, fakeUVHangTag)); err == nil {
		time.Sleep(time.Hour)
		return 0
	}
	if _, err := os.Stat(filepath.Join(dir, fakeUVFailTag)); err == nil {
		fmt.Fprintln(os.Stderr, "error: fake uv resolution failure marker")
		return 3
	}
	py := pyenv.PythonPath(envDir)
	if err := os.MkdirAll(filepath.Dir(py), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "fake uv:", err)
		return 66
	}
	if err := os.WriteFile(py, []byte("fake python"), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "fake uv:", err)
		return 67
	}
	if err := writeFakeVenvConfig(envDir); err != nil {
		fmt.Fprintln(os.Stderr, "fake uv:", err)
		return 68
	}
	return 0
}

// writeFakeVenvConfig 按真实 uv 0.13.9 的字段写 pyvenv.cfg：home 是基础解释器所在目录（Windows 是安装根目录，POSIX 是其 bin）。
// 基础解释器取 UV_PYTHON_INSTALL_DIR 里已有的 cpython-*，没有就建一个（相当于 uv 下载）。
func writeFakeVenvConfig(envDir string) error {
	base := os.Getenv("UV_PYTHON_INSTALL_DIR")
	name := "cpython-3.12.16-fake"
	if ents, _ := os.ReadDir(base); len(ents) > 0 && strings.HasPrefix(ents[0].Name(), "cpython-") {
		name = ents[0].Name()
	}
	home, exe := filepath.Join(base, name), "python.exe"
	if runtime.GOOS != "windows" {
		home, exe = filepath.Join(home, "bin"), "python3"
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(home, exe), []byte("fake base python"), 0o755); err != nil {
		return err
	}
	cfg := "home = " + home + "\nimplementation = CPython\nuv = 0.13.9\nversion_info = 3.12.16\ninclude-system-site-packages = false\n"
	return os.WriteFile(filepath.Join(envDir, "pyvenv.cfg"), []byte(cfg), 0o644)
}

func readUVCalls(t *testing.T, path string) []uvCall {
	t.Helper()
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []uvCall
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var c uvCall
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatalf("解析假 uv 记录 %q: %v", sc.Text(), err)
		}
		out = append(out, c)
	}
	return out
}

// venvFixture 准备“假 uv + 记录文件 + 插件根目录”。
type venvFixture struct {
	uvBin, record, root string
}

func newVenvFixture(t *testing.T) *venvFixture {
	t.Helper()
	testsandbox.New(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &venvFixture{uvBin: exe, record: filepath.Join(t.TempDir(), "uv-record.jsonl"), root: t.TempDir()}
	t.Setenv(fakeUVEnv, "1")
	t.Setenv(fakeUVRecord, f.record)
	return f
}

// addPlugin 写一个满足环境准备前置条件的插件目录（duohelm.toml + pyproject.toml + uv.lock）。
func (f *venvFixture) addPlugin(t *testing.T, name, id, lock string, extra ...string) string {
	t.Helper()
	dir := writePlugin(t, f.root, name, manifestFor(id))
	for file, content := range map[string]string{"pyproject.toml": "[project]\nname = \"x\"\nversion = \"0.1.0\"\n", "uv.lock": lock} {
		if lock == "" && file == "uv.lock" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range extra {
		if err := os.WriteFile(filepath.Join(dir, e), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func lockHash12(lock string) string {
	sum := sha256.Sum256([]byte(lock))
	return hex.EncodeToString(sum[:])[:pyenv.HashPrefixLen]
}

// reachedBuilder 替代默认构造器（不真的拉起 Python）：记录收到的 VenvDir，并以固定错误结束，使“环境准备已成功”
// 与“环境准备失败”在 failed 的原因里可区分。
type reachedBuilder struct{ venvDirs chan string }

const reachedMarker = "测试构造器已到达"

func (r *reachedBuilder) build(spec supervisor.LaunchSpec) (*exec.Cmd, error) {
	r.venvDirs <- spec.VenvDir
	return nil, errors.New(reachedMarker)
}

func tuneBuilder(b supervisor.CommandBuilder) func(*supervisor.Options) {
	return func(o *supervisor.Options) { o.CommandBuilder = b }
}

func TestParseDaemonArgsVenvFlags(t *testing.T) {
	cfg, err := parseDaemonArgs([]string{"--plugins-dir", "p"})
	if err != nil || cfg.AutoSetupVenv || cfg.UVBin != "" || cfg.WheelDir != "" || cfg.OfflineVenv {
		t.Fatalf("默认必须全部关闭（保持 M1–M3 行为）: cfg=%+v err=%v", cfg, err)
	}
	cfg, err = parseDaemonArgs([]string{"--plugins-dir", "p", "--auto-setup-venv", "--uv-bin", "/x/uv", "--wheel-dir", "/w", "--python-dir", "/py", "--offline-venv"})
	if err != nil || !cfg.AutoSetupVenv || cfg.UVBin != "/x/uv" || cfg.WheelDir != "/w" || cfg.PythonDir != "/py" || !cfg.OfflineVenv {
		t.Errorf("完整参数解析结果 = %+v err=%v", cfg, err)
	}
	if cfg, err = parseDaemonArgs([]string{"--plugins-dir", "p", "--auto-setup-venv"}); err != nil || !cfg.AutoSetupVenv || cfg.OfflineVenv {
		t.Errorf("只开 --auto-setup-venv 应合法且默认联网模式: cfg=%+v err=%v", cfg, err)
	}
	bad := map[string][]string{
		"--uv-bin 缺少 --auto-setup-venv":       {"--plugins-dir", "p", "--uv-bin", "/x/uv"},
		"--wheel-dir 缺少 --auto-setup-venv":    {"--plugins-dir", "p", "--wheel-dir", "/w"},
		"--python-dir 缺少 --auto-setup-venv":   {"--plugins-dir", "p", "--python-dir", "/py"},
		"显式空的 --python-dir 缺少 --auto":         {"--plugins-dir", "p", "--python-dir", ""},
		"显式空的 --python-dir":                   {"--plugins-dir", "p", "--auto-setup-venv", "--python-dir", ""},
		"空白的 --python-dir":                    {"--plugins-dir", "p", "--auto-setup-venv", "--python-dir", " "},
		"--offline-venv 缺少 --auto-setup-venv": {"--plugins-dir", "p", "--offline-venv"},
		"显式空的 --uv-bin 缺少 --auto-setup-venv":  {"--plugins-dir", "p", "--uv-bin", ""},
		"--auto-setup-venv=false 时给 --uv-bin": {"--plugins-dir", "p", "--auto-setup-venv=false", "--uv-bin", "/x/uv"},
		"显式空的 --uv-bin":                       {"--plugins-dir", "p", "--auto-setup-venv", "--uv-bin", ""},
		"空白的 --uv-bin":                        {"--plugins-dir", "p", "--auto-setup-venv", "--uv-bin", "  "},
		"显式空的 --wheel-dir":                    {"--plugins-dir", "p", "--auto-setup-venv", "--wheel-dir", ""},
		"空白的 --wheel-dir":                     {"--plugins-dir", "p", "--auto-setup-venv", "--wheel-dir", " \t"},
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

// 直接构造 daemonConfig（绕过命令行）同样必须拒绝自相矛盾的组合。
func TestRunDaemonValidatesVenvConfig(t *testing.T) {
	testsandbox.New(t)
	for name, cfg := range map[string]daemonConfig{
		"uv-bin 无 auto":  {UVBin: "/x/uv"},
		"wheel 无 auto":   {WheelDir: "/w"},
		"offline 无 auto": {OfflineVenv: true},
		"python 无 auto":  {PythonDir: "/py"},
		"空白 uv-bin":      {AutoSetupVenv: true, UVBin: " "},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.PluginsDir = t.TempDir()
			cfg.DataDir = filepath.Join(t.TempDir(), "data")
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second) // 守卫失效时 daemon 会一直运行：限时让它失败而不是挂住
			defer cancel()
			err := runDaemon(ctx, cfg, discardLogger())
			var u *usageError
			if !errors.As(err, &u) {
				t.Fatalf("runDaemon = %v，期望 usageError", err)
			}
			if _, e := os.Stat(cfg.DataDir); !errors.Is(e, os.ErrNotExist) {
				t.Errorf("用法错误不应创建数据目录: %v", e)
			}
		})
	}
}

func TestRunDaemonRejectsBadWheelDirBeforeSideEffects(t *testing.T) {
	f := newVenvFixture(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	err := runRefused(t, daemonConfig{PluginsDir: f.root, DataDir: dataDir, AutoSetupVenv: true, UVBin: f.uvBin, WheelDir: filepath.Join(t.TempDir(), "no-such-wheels")})
	if !strings.Contains(err.Error(), "wheel-dir") {
		t.Errorf("错误应指明 --wheel-dir: %v", err)
	}
	if _, e := os.Stat(dataDir); !errors.Is(e, os.ErrNotExist) {
		t.Errorf("拒绝启动不应创建数据目录: %v", e)
	}
}

// 主路径：两个健康插件各自在数据目录得到独立环境；坏插件（uv 失败、缺 uv.lock）只让自己 failed 并带明确原因；
// 用户停用的插件不建环境；插件目录一个字节也不写；参数（离线、wheel 目录）原样交给 uv。
func TestDaemonAutoSetupVenvIsolatesFailures(t *testing.T) {
	f := newVenvFixture(t)
	goodLock, otherLock := "version = 1\n# good\n", "version = 1\n# other\n"
	good := f.addPlugin(t, "good", "cn.test.good", goodLock)
	other := f.addPlugin(t, "other", "cn.test.other", otherLock)
	bad := f.addPlugin(t, "bad", "cn.test.bad", "version = 1\n# bad\n", fakeUVFailTag)
	f.addPlugin(t, "nolock", "cn.test.nolock", "")
	off := f.addPlugin(t, "off", "cn.test.off", "version = 1\n# off\n")
	wheelDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	seedConfig(t, dataDir, disabledKey, `["off"]`)
	before := map[string]string{}
	for _, d := range []string{good, other, bad, off} {
		before[d] = dirListing(t, d)
	}

	rb := &reachedBuilder{venvDirs: make(chan string, 8)}
	h := startDaemon(t, daemonConfig{
		PluginsDir: f.root, RuntimeDir: t.TempDir(), DataDir: dataDir, AutoSetupVenv: true, UVBin: f.uvBin, WheelDir: wheelDir, OfflineVenv: true,
		tune: tuneBuilder(rb.build),
	})
	for _, name := range []string{"good", "other", "bad", "nolock"} {
		waitState(t, h.mgr, name, supervisor.StateFailed, 60*time.Second)
	}
	st := h.mgr.Statuses()

	for _, name := range []string{"good", "other"} {
		if !strings.Contains(st[name].Reason, reachedMarker) {
			t.Errorf("%s: 环境准备成功后应走到构造器，失败原因 = %q", name, st[name].Reason)
		}
	}
	gotDirs := map[string]bool{}
	for range 2 {
		select {
		case d := <-rb.venvDirs:
			gotDirs[d] = true
		case <-time.After(10 * time.Second):
			t.Fatal("构造器没有收到两个健康插件的 VenvDir")
		}
	}
	for id, lock := range map[string]string{"cn.test.good": goodLock, "cn.test.other": otherLock} {
		want := filepath.Join(dataDir, "venvs", id+"-"+lockHash12(lock))
		if !gotDirs[want] {
			t.Errorf("构造器应收到环境目录 %s，实际 %v", want, gotDirs)
		}
		if _, err := os.Stat(pyenv.PythonPath(want)); err != nil {
			t.Errorf("环境内应有解释器: %v", err)
		}
	}
	if len(rb.venvDirs) != 0 {
		t.Errorf("失败的插件不得走到构造器，却多收到 %d 个 VenvDir", len(rb.venvDirs))
	}
	if r := st["bad"].Reason; !strings.Contains(r, "自动准备插件环境失败") || !strings.Contains(r, "fake uv resolution failure marker") || strings.Contains(r, reachedMarker) {
		t.Errorf("uv 失败的插件应带 uv 的失败原因且不到达构造器: %q", r)
	}
	if r := st["nolock"].Reason; !strings.Contains(r, "uv.lock") || strings.Contains(r, reachedMarker) {
		t.Errorf("缺 uv.lock 的插件应带明确原因: %q", r)
	}
	if got := st["off"].State; got != supervisor.StateOff {
		t.Errorf("停用的插件应保持 off，实际 %v", got)
	}
	if entries, err := os.ReadDir(filepath.Join(dataDir, "venvs")); err != nil || len(entries) != 2 {
		t.Errorf("数据目录 venvs 下应恰有两个健康插件的环境（失败的已清理、停用的没建）: %v %v", entries, err)
	}

	calls := readUVCalls(t, f.record)
	if len(calls) != 3 { // good、other、bad；nolock 在前置校验就失败，off 不会走到
		t.Fatalf("uv sync 应只被调用 3 次（good、other、bad），实际 %d: %+v", len(calls), calls)
	}
	for _, c := range calls {
		for _, want := range []string{"--frozen", "--no-dev", "--offline", "--no-index"} {
			if !slices.Contains(c.Args, want) {
				t.Errorf("uv 参数缺 %s: %v", want, c.Args)
			}
		}
		i := slices.Index(c.Args, "--find-links")
		if i < 0 || i+1 >= len(c.Args) || c.Args[i+1] != wheelDir {
			t.Errorf("--find-links 应指向 --wheel-dir %s: %v", wheelDir, c.Args)
		}
	}

	if err := h.stop(t); err != nil {
		t.Errorf("存在 failed 插件时停机应成功: %v", err)
	}
	for d, want := range before {
		if got := dirListing(t, d); got != want {
			t.Errorf("插件目录 %s 不得被写入：\n之前 %s\n之后 %s", d, want, got)
		}
	}
}

func dirListing(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			// 不记目录的时间与大小：Windows 可能延迟刷新目录的修改时间，没有新写入时两次读到的值也会不同。
			lines = append(lines, rel+" dir")
			return nil
		}
		lines = append(lines, fmt.Sprintf("%s|%d|%d", rel, fi.Size(), fi.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

// 环境已就绪时再次启动插件不再调用 uv（幂等）；人修好故障后重新 Start 会重新准备并成功。
func TestDaemonAutoSetupVenvIdempotentAndRetry(t *testing.T) {
	f := newVenvFixture(t)
	dir := f.addPlugin(t, "p", "cn.test.p", "version = 1\n# p\n", fakeUVFailTag)
	rb := &reachedBuilder{venvDirs: make(chan string, 8)}
	h := startDaemon(t, daemonConfig{PluginsDir: f.root, RuntimeDir: t.TempDir(), AutoSetupVenv: true, UVBin: f.uvBin, tune: tuneBuilder(rb.build)})
	waitState(t, h.mgr, "p", supervisor.StateFailed, 60*time.Second)
	if r := h.mgr.Statuses()["p"].Reason; !strings.Contains(r, "fake uv resolution failure marker") {
		t.Fatalf("首次失败原因 = %q", r)
	}
	if err := os.Remove(filepath.Join(dir, fakeUVFailTag)); err != nil {
		t.Fatal(err)
	}
	sup, _ := h.mgr.Get("p")
	for i := 1; i <= 2; i++ { // 修好后连续两次 Start：第一次建环境，第二次幂等跳过
		if err := sup.Start(); err != nil {
			t.Fatalf("第 %d 次 Start: %v", i, err)
		}
		waitReason(t, h.mgr, "p", reachedMarker)
	}
	if n := len(readUVCalls(t, f.record)); n != 2 { // 失败一次 + 成功一次；第二次 Start 不得再调用 uv
		t.Errorf("uv 应被调用 2 次（失败 1 + 成功 1，之后幂等跳过），实际 %d", n)
	}
	if err := h.stop(t); err != nil {
		t.Error(err)
	}
}

// waitReason 等待插件处于 failed 且原因包含 sub（Start 会让状态先离开 failed 再回来，所以按原因判定）。
func waitReason(t *testing.T, mgr *supervisor.Manager, name, sub string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if st := mgr.Statuses()[name]; st.State == supervisor.StateFailed && strings.Contains(st.Reason, sub) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("插件 %s 60 秒内没有以包含 %q 的原因进入 failed: %+v", name, sub, mgr.Statuses()[name])
}

// 找不到 uv：每个插件各自 failed 并说明原因，daemon 本身照常运行与停机。
func TestDaemonAutoSetupVenvMissingUV(t *testing.T) {
	f := newVenvFixture(t)
	f.addPlugin(t, "a", "cn.test.a", "version = 1\n# a\n")
	f.addPlugin(t, "b", "cn.test.b", "version = 1\n# b\n")
	h := startDaemon(t, daemonConfig{
		PluginsDir: f.root, RuntimeDir: t.TempDir(), AutoSetupVenv: true,
		UVBin: filepath.Join(t.TempDir(), "no-such-uv"), exeDir: t.TempDir(),
	})
	for _, n := range []string{"a", "b"} {
		st := waitState(t, h.mgr, n, supervisor.StateFailed, 60*time.Second)
		if !strings.Contains(st.Reason, "定位 uv 失败") {
			t.Errorf("%s: 原因应说明定位 uv 失败: %q", n, st.Reason)
		}
	}
	if err := h.stop(t); err != nil {
		t.Errorf("停机应成功: %v", err)
	}
}

// 随附的 uv（可执行文件同目录）优先于 PATH：不给 --uv-bin 时从 exeDir 找。
func TestDaemonAutoSetupVenvBundledUV(t *testing.T) {
	f := newVenvFixture(t)
	f.addPlugin(t, "a", "cn.test.a", "version = 1\n# a\n")
	exeDir := t.TempDir()
	name := "uv"
	if runtime.GOOS == "windows" {
		name = "uv.exe"
	}
	copyFile(t, f.uvBin, filepath.Join(exeDir, name))
	rb := &reachedBuilder{venvDirs: make(chan string, 4)}
	h := startDaemon(t, daemonConfig{PluginsDir: f.root, RuntimeDir: t.TempDir(), AutoSetupVenv: true, exeDir: exeDir, tune: tuneBuilder(rb.build)})
	waitReason(t, h.mgr, "a", reachedMarker)
	if n := len(readUVCalls(t, f.record)); n != 1 {
		t.Errorf("随附 uv 应被调用 1 次，实际 %d", n)
	}
	if err := h.stop(t); err != nil {
		t.Error(err)
	}
}

// 随包内置的 Python（--python-dir）：uv 只用其中的受管 Python（UV_PYTHON_INSTALL_DIR 指向它，only-managed，永不下载）；
// 不给 --python-dir 时保持原行为（不设 only-managed）；目录不存在在启动前即被拒绝。
func TestDaemonAutoSetupVenvBundledPython(t *testing.T) {
	f := newVenvFixture(t)
	f.addPlugin(t, "a", "cn.test.a", "version = 1\n# a\n")
	pythonDir := t.TempDir()
	rb := &reachedBuilder{venvDirs: make(chan string, 4)}
	h := startDaemon(t, daemonConfig{PluginsDir: f.root, RuntimeDir: t.TempDir(), AutoSetupVenv: true, UVBin: f.uvBin, PythonDir: pythonDir, tune: tuneBuilder(rb.build)})
	waitReason(t, h.mgr, "a", reachedMarker)
	calls := readUVCalls(t, f.record)
	if len(calls) != 1 {
		t.Fatalf("uv 应被调用 1 次，实际 %d", len(calls))
	}
	if c := calls[0]; c.PythonDir != pythonDir || c.PyPref != "only-managed" || c.PyDownloads != "never" {
		t.Errorf("uv 应只使用内置的受管 Python: %+v（期望目录 %s）", c, pythonDir)
	}
	if err := h.stop(t); err != nil {
		t.Error(err)
	}

	f2 := newVenvFixture(t)
	f2.addPlugin(t, "a", "cn.test.a", "version = 1\n# a\n")
	rb2 := &reachedBuilder{venvDirs: make(chan string, 4)}
	h2 := startDaemon(t, daemonConfig{PluginsDir: f2.root, RuntimeDir: t.TempDir(), AutoSetupVenv: true, UVBin: f2.uvBin, tune: tuneBuilder(rb2.build)})
	waitReason(t, h2.mgr, "a", reachedMarker)
	if c := readUVCalls(t, f2.record)[0]; c.PyPref != "" {
		t.Errorf("未给 --python-dir 时不得设置 UV_PYTHON_PREFERENCE: %+v", c)
	}
	if err := h2.stop(t); err != nil {
		t.Error(err)
	}

	f3 := newVenvFixture(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	err := runRefused(t, daemonConfig{PluginsDir: f3.root, DataDir: dataDir, AutoSetupVenv: true, UVBin: f3.uvBin, PythonDir: filepath.Join(t.TempDir(), "no-such-python")})
	if !strings.Contains(err.Error(), "python-dir") {
		t.Errorf("错误应指明 --python-dir: %v", err)
	}
	if _, e := os.Stat(dataDir); !errors.Is(e, os.ErrNotExist) {
		t.Errorf("拒绝启动不应创建数据目录: %v", e)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o755); err != nil {
		t.Fatal(err)
	}
}

// uv sync 进行中停用插件：经 spec.Ctx 取消，Stop 及时返回，插件回到 off，且不留下半成品环境；不拖慢停机。
func TestDaemonAutoSetupVenvStopCancelsSync(t *testing.T) {
	f := newVenvFixture(t)
	f.addPlugin(t, "slow", "cn.test.slow", "version = 1\n# slow\n", fakeUVHangTag)
	dataDir := filepath.Join(t.TempDir(), "data")
	rb := &reachedBuilder{venvDirs: make(chan string, 4)}
	h := startDaemon(t, daemonConfig{PluginsDir: f.root, RuntimeDir: t.TempDir(), DataDir: dataDir, AutoSetupVenv: true, UVBin: f.uvBin, tune: tuneBuilder(rb.build)})
	deadline := time.Now().Add(60 * time.Second)
	for len(readUVCalls(t, f.record)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("假 uv 一直没有被调用")
		}
		time.Sleep(20 * time.Millisecond)
	}
	sup, _ := h.mgr.Get("slow")
	done := make(chan error, 1)
	go func() { done <- sup.Stop() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Stop: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("同步进行中 Stop 超过 30 秒没有返回：spec.Ctx 没有传给环境准备")
	}
	if got := h.mgr.Statuses()["slow"].State; got != supervisor.StateOff {
		t.Errorf("Stop 后应为 off，实际 %v", got)
	}
	if err := h.stop(t); err != nil {
		t.Error(err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dataDir, "venvs")); len(entries) != 0 {
		t.Errorf("被取消的同步不得留下环境目录: %v", entries)
	}
	if _, err := os.Stat(apistate.Path(dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("daemon 退出后状态文件应已删除: %v", err)
	}
}

// Windows 可能延迟刷新目录的修改时间：目录时间变化不算改动，文件变化与条目增减仍要能看出来。
func TestDirListingIgnoresDirTimes(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	file := filepath.Join(sub, "f")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := dirListing(t, root)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(sub, later, later); err != nil {
		t.Fatal(err)
	}
	if after := dirListing(t, root); after != before {
		t.Fatalf("只有目录时间变化，快照不应改变:\n前:\n%s\n后:\n%s", before, after)
	}
	if err := os.Chtimes(file, later, later); err != nil {
		t.Fatal(err)
	}
	changed := dirListing(t, root)
	if changed == before {
		t.Fatal("文件被改写，快照应改变")
	}
	if err := os.Mkdir(filepath.Join(sub, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if dirListing(t, root) == changed {
		t.Fatal("新增空目录，快照应改变")
	}
}

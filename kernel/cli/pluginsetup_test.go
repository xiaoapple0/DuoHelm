package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/pyenv"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// plugin setup 的测试：假 uv 是本测试二进制重入（TestMain），不依赖宿主的 uv，不联网，不碰真实用户目录。

const (
	fakeUVEnv    = "CLI_TEST_FAKE_UV"
	fakeUVRecord = "CLI_TEST_UV_RECORD"
	fakeFailTag  = "FAKE_UV_FAIL" // 插件目录里有这个文件时假 uv 的 sync 失败
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeUVEnv) != "" {
		os.Exit(fakeUV(os.Args[1:]))
	}
	os.Exit(m.Run())
}

type uvCall struct {
	Args []string `json:"args"`
	Env  string   `json:"env"` // UV_PROJECT_ENVIRONMENT
	// PythonDir、PyPref、PyDownloads 是 UV_PYTHON_INSTALL_DIR、UV_PYTHON_PREFERENCE、UV_PYTHON_DOWNLOADS。
	PythonDir, PyPref, PyDownloads string
}

func fakeUV(args []string) int {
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
	if _, err := os.Stat(filepath.Join(dir, fakeFailTag)); err == nil {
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

type setupFixture struct {
	t                   *testing.T
	uvBin, record       string
	pluginsDir, dataDir string
}

func newSetupFixture(t *testing.T) *setupFixture {
	t.Helper()
	testsandbox.New(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &setupFixture{t: t, uvBin: exe, record: filepath.Join(t.TempDir(), "uv.jsonl"), pluginsDir: t.TempDir(), dataDir: filepath.Join(t.TempDir(), "data")}
	t.Setenv(fakeUVEnv, "1")
	t.Setenv(fakeUVRecord, f.record)
	return f
}

const setupManifest = "[plugin]\nid = \"%s\"\nname = \"x\"\nversion = \"0.1.0\"\n"

// plugin 写一个插件目录；lock 为空表示不写 uv.lock。
func (f *setupFixture) plugin(name, id, lock string, extra ...string) string {
	f.t.Helper()
	dir := filepath.Join(f.pluginsDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	files := map[string]string{"duohelm.toml": fmt.Sprintf(setupManifest, id), "pyproject.toml": "[project]\nname = \"x\"\nversion = \"0.1.0\"\n"}
	if lock != "" {
		files["uv.lock"] = lock
	}
	for _, e := range extra {
		files[e] = "x"
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	return dir
}

func (f *setupFixture) args(extra ...string) []string {
	return append([]string{"plugin", "setup", "--plugins-dir", f.pluginsDir, "--data-dir", f.dataDir, "--uv-bin", f.uvBin}, extra...)
}

func (f *setupFixture) calls() []uvCall {
	f.t.Helper()
	file, err := os.Open(f.record)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	var out []uvCall
	sc := bufio.NewScanner(file)
	for sc.Scan() {
		var c uvCall
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func envDirFor(dataDir, id, lock string) string {
	sum := sha256.Sum256([]byte(lock))
	return filepath.Join(dataDir, "venvs", id+"-"+hex.EncodeToString(sum[:])[:pyenv.HashPrefixLen])
}

func listing(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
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
	}); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func parseReport(t *testing.T, out string) setupReport {
	t.Helper()
	var r setupReport
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("stdout 不是合法 JSON: %v\n%s", err, out)
	}
	return r
}

func TestPluginSetupUsageErrors(t *testing.T) {
	f := newSetupFixture(t)
	f.plugin("a", "cn.test.a", "version = 1\n")
	base := []string{"plugin", "setup", "--plugins-dir", f.pluginsDir, "--data-dir", f.dataDir, "--uv-bin", f.uvBin}
	cases := map[string][]string{
		"既无名称也无 --all":     {"plugin", "setup", "--plugins-dir", f.pluginsDir},
		"名称与 --all 同时给出":   append(slices.Clone(base), "a", "--all"),
		"多个名称":             append(slices.Clone(base), "a", "b"),
		"缺 --plugins-dir":  {"plugin", "setup", "a", "--data-dir", f.dataDir},
		"空白 --plugins-dir": {"plugin", "setup", "a", "--plugins-dir", " "},
		"空 --uv-bin":       append(slices.Clone(base[:len(base)-2]), "--uv-bin", "", "a"),
		"空白 --wheel-dir":   append(slices.Clone(base), "--wheel-dir", "  ", "a"),
		"空白 --python-dir":  append(slices.Clone(base), "--python-dir", "  ", "a"),
		"空 --data-dir":     {"plugin", "setup", "a", "--plugins-dir", f.pluginsDir, "--data-dir", ""},
		"名称含 ..":           append(slices.Clone(base), "../a"),
		"名称含斜杠":            append(slices.Clone(base), "x/a"),
		"名称含反斜杠":           append(slices.Clone(base), `x\a`),
		"名称是 .":            append(slices.Clone(base), "."),
		"名称以 . 开头":         append(slices.Clone(base), ".a"),
		"名称空白":             append(slices.Clone(base), " "),
		"未知参数":             append(slices.Clone(base), "--bogus", "a"),
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			r := exec(t, Env{}, args...)
			if r.code != 2 {
				t.Errorf("退出码 = %d（err=%v），期望 2", r.code, r.err)
			}
			if r.stdout != "" {
				t.Errorf("用法错误不得向 stdout 写内容: %q", r.stdout)
			}
		})
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("用法错误不得调用 uv，实际 %d 次", n)
	}
}

func TestPluginSetupSinglePluginHumanAndIdempotent(t *testing.T) {
	f := newSetupFixture(t)
	lock := "version = 1\n# a\n"
	dir := f.plugin("a", "cn.test.a", lock)
	f.plugin("b", "cn.test.b", "version = 1\n# b\n") // 只处理 a
	before := listing(t, dir)

	r := exec(t, Env{}, f.args("a")...)
	if r.code != 0 {
		t.Fatalf("退出码 = %d err=%v stderr=%q", r.code, r.err, r.stderr)
	}
	wantEnv := envDirFor(f.dataDir, "cn.test.a", lock)
	for _, want := range []string{"NAME", "cn.test.a", "synced", wantEnv} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("人类输出缺 %q:\n%s", want, r.stdout)
		}
	}
	if _, err := os.Stat(pyenv.PythonPath(wantEnv)); err != nil {
		t.Errorf("环境内应有解释器: %v", err)
	}
	if _, err := os.Stat(envDirFor(f.dataDir, "cn.test.b", "version = 1\n# b\n")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("没有指定 b，不应为它建环境: %v", err)
	}

	r = exec(t, Env{}, f.args("a")...) // 幂等
	if r.code != 0 || !strings.Contains(r.stdout, "ready") || strings.Contains(r.stdout, "synced") {
		t.Errorf("第二次应为 ready 且不再 sync: code=%d\n%s", r.code, r.stdout)
	}
	if n := len(f.calls()); n != 1 {
		t.Errorf("uv sync 应只调用 1 次，实际 %d", n)
	}
	if got := listing(t, dir); got != before {
		t.Errorf("插件目录不得被写入:\n之前 %s\n之后 %s", before, got)
	}
	// 不连接内核、不写审计：数据目录里只有 pyenv 自己的目录，没有状态文件与数据库。
	entries, err := os.ReadDir(f.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !slices.Contains([]string{"venvs", "python", "uv-cache"}, e.Name()) {
			t.Errorf("数据目录里出现了 %q：plugin setup 不应触碰内核状态与数据库", e.Name())
		}
	}
}

func TestPluginSetupAllIsolatesFailuresAndJSON(t *testing.T) {
	f := newSetupFixture(t)
	goodLock := "version = 1\n# good\n"
	f.plugin("good", "cn.test.good", goodLock)
	f.plugin("bad", "cn.test.bad", "version = 1\n# bad\n", fakeFailTag)
	f.plugin("nolock", "cn.test.nolock", "")
	f.plugin(".hidden", "cn.test.hidden", "version = 1\n# h\n") // 以 . 开头：与 daemon 一样跳过
	if err := os.MkdirAll(filepath.Join(f.pluginsDir, "not-a-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.pluginsDir, "stray.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := exec(t, Env{}, f.args("--all", "--json")...)
	if r.code != 1 {
		t.Fatalf("有失败时退出码应为 1，实际 %d（err=%v）", r.code, r.err)
	}
	rep := parseReport(t, r.stdout) // 失败时仍先输出完整结果
	if rep.OK || rep.DataDir != f.dataDir || rep.UV == "" || rep.Offline {
		t.Errorf("顶层字段 = %+v", rep)
	}
	got := map[string]setupEntry{}
	var order []string
	for _, e := range rep.Plugins {
		got[e.Name] = e
		order = append(order, e.Name)
	}
	if !slices.Equal(order, []string{"bad", "good", "nolock"}) {
		t.Errorf("应只处理含清单的非点号目录并按名称升序: %v", order)
	}
	if g := got["good"]; !g.OK || !g.Synced || g.PluginID != "cn.test.good" || g.EnvDir != envDirFor(f.dataDir, "cn.test.good", goodLock) || g.Python != pyenv.PythonPath(g.EnvDir) || g.Error != "" {
		t.Errorf("good = %+v", g)
	}
	if b := got["bad"]; b.OK || !strings.Contains(b.Error, "fake uv resolution failure marker") {
		t.Errorf("bad 应失败并带 uv 的原因: %+v", b)
	}
	if n := got["nolock"]; n.OK || !strings.Contains(n.Error, "uv.lock") {
		t.Errorf("nolock 应失败并指出 uv.lock: %+v", n)
	}
	if _, err := os.Stat(pyenv.PythonPath(got["good"].EnvDir)); err != nil {
		t.Errorf("好插件的环境不得受坏插件影响: %v", err)
	}
	if !strings.Contains(r.err.Error(), "2 个插件") {
		t.Errorf("错误应说明失败个数: %v", r.err)
	}

	// 人类输出：同样列出全部，失败原因里的控制字符被转义。
	r = exec(t, Env{}, f.args("--all")...)
	if r.code != 1 || !strings.Contains(r.stdout, "failed") || !strings.Contains(r.stdout, "ready") {
		t.Errorf("人类输出应同时含 failed 与 ready: code=%d\n%s", r.code, r.stdout)
	}
	if strings.Contains(r.stdout, "\r") {
		t.Errorf("输出含未转义的控制字符: %q", r.stdout)
	}
}

func TestPluginSetupAllWithNoPlugins(t *testing.T) {
	f := newSetupFixture(t)
	r := exec(t, Env{}, f.args("--all")...)
	if r.code != 0 || !strings.Contains(r.stdout, "没有插件") {
		t.Errorf("空插件目录应成功并提示没有插件: code=%d %q", r.code, r.stdout)
	}
	r = exec(t, Env{}, f.args("--all", "--json")...)
	if rep := parseReport(t, r.stdout); !rep.OK || rep.Plugins == nil || len(rep.Plugins) != 0 {
		t.Errorf("JSON 的 plugins 应是空数组而不是 null: %s", r.stdout)
	}
}

func TestPluginSetupNamedMissing(t *testing.T) {
	f := newSetupFixture(t)
	f.plugin("a", "cn.test.a", "version = 1\n")
	if err := os.MkdirAll(filepath.Join(f.pluginsDir, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nope", "plain"} {
		r := exec(t, Env{}, f.args(name)...)
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), name) {
			t.Errorf("%s: 应以退出码 1 报“没有插件”且 stdout 为空: code=%d err=%v out=%q", name, r.code, r.err, r.stdout)
		}
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("找不到插件时不得调用 uv，实际 %d 次", n)
	}
}

func TestPluginSetupOfflineAndWheelDirArgs(t *testing.T) {
	f := newSetupFixture(t)
	f.plugin("a", "cn.test.a", "version = 1\n")
	wheels := t.TempDir()
	r := exec(t, Env{}, f.args("a", "--offline", "--wheel-dir", wheels, "--json")...)
	if r.code != 0 {
		t.Fatalf("退出码 %d err=%v", r.code, r.err)
	}
	if rep := parseReport(t, r.stdout); !rep.Offline {
		t.Error("JSON 应标明 offline")
	}
	calls := f.calls()
	if len(calls) != 1 {
		t.Fatalf("uv 调用 = %+v", calls)
	}
	for _, want := range []string{"--frozen", "--no-dev", "--offline", "--no-index"} {
		if !slices.Contains(calls[0].Args, want) {
			t.Errorf("uv 参数缺 %s: %v", want, calls[0].Args)
		}
	}
	if i := slices.Index(calls[0].Args, "--find-links"); i < 0 || calls[0].Args[i+1] != wheels {
		t.Errorf("--find-links 应为 %s: %v", wheels, calls[0].Args)
	}

	f2 := newSetupFixture(t) // 不带 --offline 时不得出现离线参数
	f2.plugin("a", "cn.test.a", "version = 1\n")
	if r := exec(t, Env{}, f2.args("a")...); r.code != 0 {
		t.Fatalf("退出码 %d err=%v", r.code, r.err)
	}
	if c := f2.calls(); len(c) != 1 || slices.Contains(c[0].Args, "--offline") || slices.Contains(c[0].Args, "--find-links") {
		t.Errorf("默认联网模式不应带 --offline / --find-links: %+v", c)
	}
}

// 随包内置的 Python：uv 只用 --python-dir 里的受管 Python，不用系统 Python、不下载；不给时保持原行为。
func TestPluginSetupBundledPython(t *testing.T) {
	f := newSetupFixture(t)
	f.plugin("a", "cn.test.a", "version = 1\n")
	pythonDir := t.TempDir()
	if r := exec(t, Env{}, f.args("a", "--python-dir", pythonDir)...); r.code != 0 {
		t.Fatalf("退出码 %d err=%v", r.code, r.err)
	}
	if c := f.calls(); len(c) != 1 || c[0].PythonDir != pythonDir || c[0].PyPref != "only-managed" || c[0].PyDownloads != "never" {
		t.Errorf("uv 应只使用内置的受管 Python: %+v（期望目录 %s）", c, pythonDir)
	}

	f2 := newSetupFixture(t)
	f2.plugin("a", "cn.test.a", "version = 1\n")
	if r := exec(t, Env{}, f2.args("a")...); r.code != 0 {
		t.Fatalf("退出码 %d err=%v", r.code, r.err)
	}
	if c := f2.calls(); len(c) != 1 || c[0].PyPref != "" {
		t.Errorf("未给 --python-dir 时不得设置 UV_PYTHON_PREFERENCE: %+v", c)
	}
}

func TestPluginSetupRejectsBadDirsBeforeUV(t *testing.T) {
	f := newSetupFixture(t)
	f.plugin("a", "cn.test.a", "version = 1\n")
	for name, args := range map[string][]string{
		"wheel-dir 不存在":   f.args("a", "--wheel-dir", filepath.Join(t.TempDir(), "none")),
		"python-dir 不存在":  f.args("a", "--python-dir", filepath.Join(t.TempDir(), "none")),
		"plugins-dir 不存在": {"plugin", "setup", "a", "--plugins-dir", filepath.Join(t.TempDir(), "none"), "--uv-bin", f.uvBin, "--data-dir", f.dataDir},
	} {
		r := exec(t, Env{}, args...)
		if r.code != 1 || r.stdout != "" {
			t.Errorf("%s: code=%d err=%v out=%q", name, r.code, r.err, r.stdout)
		}
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("目录参数无效时不得调用 uv，实际 %d 次", n)
	}
	if _, err := os.Stat(f.dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("目录参数无效时不得创建数据目录: %v", err)
	}
}

func TestPluginSetupUVResolution(t *testing.T) {
	f := newSetupFixture(t)
	f.plugin("a", "cn.test.a", "version = 1\n")
	noUV := []string{"plugin", "setup", "a", "--plugins-dir", f.pluginsDir, "--data-dir", f.dataDir}

	r := exec(t, Env{}, append(slices.Clone(noUV), "--uv-bin", filepath.Join(t.TempDir(), "no-such-uv"))...)
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "uv") {
		t.Errorf("显式 uv 不可用应以退出码 1 失败: code=%d err=%v", r.code, r.err)
	}

	exeDir := t.TempDir() // 随附的 uv：--uv-bin 省略时从 Env.ExeDir 找
	name := "uv"
	if runtime.GOOS == "windows" {
		name = "uv.exe"
	}
	b, err := os.ReadFile(f.uvBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(exeDir, name), b, 0o755); err != nil {
		t.Fatal(err)
	}
	r = exec(t, Env{ExeDir: exeDir}, noUV...)
	if r.code != 0 {
		t.Fatalf("随附 uv 应可用: code=%d err=%v", r.code, r.err)
	}
	if n := len(f.calls()); n != 1 {
		t.Errorf("随附 uv 应被调用 1 次，实际 %d", n)
	}
}

// Windows 可能延迟刷新目录的修改时间：目录时间变化不算改动，文件变化与条目增减仍要能看出来。
func TestListingIgnoresDirTimes(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	file := filepath.Join(sub, "f")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := listing(t, root)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(sub, later, later); err != nil {
		t.Fatal(err)
	}
	if after := listing(t, root); after != before {
		t.Fatalf("只有目录时间变化，快照不应改变:\n前:\n%s\n后:\n%s", before, after)
	}
	if err := os.Chtimes(file, later, later); err != nil {
		t.Fatal(err)
	}
	changed := listing(t, root)
	if changed == before {
		t.Fatal("文件被改写，快照应改变")
	}
	if err := os.Mkdir(filepath.Join(sub, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if listing(t, root) == changed {
		t.Fatal("新增空目录，快照应改变")
	}
}

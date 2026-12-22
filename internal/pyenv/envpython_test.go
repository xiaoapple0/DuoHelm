package pyenv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 本文件覆盖“环境指向的 Python 是否仍可用、是否属于当前内置 Python”（Issue #167）。除路径与解析的少量单元测试外，
// 都经 EnsureEnv 断言行为。假 uv 按真实 uv 的字段写 pyvenv.cfg。

// app 是一份“程序目录”：python/ 下有一个受管 Python。
func newApp(t *testing.T, root, name string) (pythonDir string) {
	t.Helper()
	dir := filepath.Join(root, name, "python")
	home, exe := filepath.Join(dir, "cpython-3.12.16-fake"), "python.exe"
	if runtime.GOOS != "windows" {
		home, exe = filepath.Join(home, "bin"), "python3"
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, exe), "base")
	return dir
}

func fakeHome(pythonDir string) string {
	home := filepath.Join(pythonDir, "cpython-3.12.16-fake")
	if runtime.GOOS != "windows" {
		home = filepath.Join(home, "bin")
	}
	return home
}

func managedOpts(t *testing.T, uv, pythonDir string) Options {
	t.Helper()
	o := baseOpts(t, uv)
	o.PythonDir, o.ManagedPythonOnly, o.Offline = pythonDir, true, true
	return o
}

func ensure(t *testing.T, o Options, wantSynced bool) Result {
	t.Helper()
	r, err := EnsureEnv(context.Background(), o)
	if err != nil {
		t.Fatalf("EnsureEnv: %v", err)
	}
	if r.Synced != wantSynced {
		t.Fatalf("Synced = %v，期望 %v（%+v）", r.Synced, wantSynced, r)
	}
	return r
}

func setHome(t *testing.T, envDir, home string) {
	t.Helper()
	writeFile(t, filepath.Join(envDir, "pyvenv.cfg"), "home = "+home+"\nversion_info = 3.12.16\n")
}

func envHome(t *testing.T, envDir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(envDir, "pyvenv.cfg"))
	if err != nil {
		t.Fatal(err)
	}
	home, _, _ := strings.Cut(strings.TrimPrefix(string(b), "home = "), "\n")
	return home
}

func TestEnsureEnvRebuildsInPlaceWhenPythonMoved(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	root := t.TempDir()
	o := managedOpts(t, uv, newApp(t, root, "app-1"))
	r1 := ensure(t, o, true)
	ensure(t, o, false)

	if err := os.Rename(filepath.Join(root, "app-1"), filepath.Join(root, "app-2")); err != nil {
		t.Fatal(err)
	}
	o.PythonDir = filepath.Join(root, "app-2", "python")
	r2 := ensure(t, o, true) // 旧代码在这里误判为就绪
	if r2.EnvDir != r1.EnvDir {
		t.Errorf("旧 Python 已不存在，应在原目录重建: %s → %s", r1.EnvDir, r2.EnvDir)
	}
	if got, want := envHome(t, r2.EnvDir), fakeHome(o.PythonDir); got != want {
		t.Errorf("home = %s，期望 %s", got, want)
	}
	ensure(t, o, false)
}

func TestEnsureEnvRebuildsWhenBundledPythonVersionChanged(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	o := managedOpts(t, uv, newApp(t, t.TempDir(), "app"))
	r1 := ensure(t, o, true)
	// 原地升级：安装目录不变，内置 Python 的版本目录换了名字。
	if err := os.Rename(filepath.Join(o.PythonDir, "cpython-3.12.16-fake"), filepath.Join(o.PythonDir, "cpython-3.12.17-fake")); err != nil {
		t.Fatal(err)
	}
	r2 := ensure(t, o, true)
	if r2.EnvDir != r1.EnvDir || !strings.Contains(envHome(t, r2.EnvDir), "3.12.17") {
		t.Errorf("应在原目录重建并指向新版本: %+v home=%s", r2, envHome(t, r2.EnvDir))
	}
	ensure(t, o, false)
}

func TestEnsureEnvRebuildsWhenHomeHasNoInterpreter(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	o := managedOpts(t, uv, newApp(t, t.TempDir(), "app"))
	ensure(t, o, true)
	ents, err := os.ReadDir(fakeHome(o.PythonDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents { // home 目录还在，但里面的解释器没了
		mustRemove(t, filepath.Join(fakeHome(o.PythonDir), e.Name()))
	}
	ensure(t, o, true)
}

// 两份程序共用一个数据目录、内置 Python 都有效：不碰对方的环境，各用各的，轮流使用不再重建。
func TestEnsureEnvTwoAppsShareDataDir(t *testing.T) {
	testsandbox.New(t)
	uv, record := useFakeUV(t, "ok")
	root := t.TempDir()
	a := managedOpts(t, uv, newApp(t, root, "python-app"))
	b := a
	b.PythonDir = newApp(t, root, "python-app-old") // 名字前缀相同：不能按字符串前缀判断
	ra := ensure(t, a, true)
	before := snapshotTree(t, ra.EnvDir)

	rb := ensure(t, b, true)
	if rb.EnvDir == ra.EnvDir || !strings.HasPrefix(filepath.Base(rb.EnvDir), filepath.Base(ra.EnvDir)+"-") {
		t.Fatalf("应新建到带 Python 标识的目录: a=%s b=%s", ra.EnvDir, rb.EnvDir)
	}
	if rb.Python != PythonPath(rb.EnvDir) {
		t.Errorf("Python 路径应随环境目录: %+v", rb)
	}
	for range 2 {
		if r := ensure(t, a, false); r.EnvDir != ra.EnvDir {
			t.Errorf("a 应继续用原环境: %s", r.EnvDir)
		}
		if r := ensure(t, b, false); r.EnvDir != rb.EnvDir {
			t.Errorf("b 应继续用自己的环境: %s", r.EnvDir)
		}
	}
	if after := snapshotTree(t, ra.EnvDir); after != before {
		t.Errorf("a 的环境被改动:\n前:\n%s\n后:\n%s", before, after)
	}
	if n := len(readRecords(t, record)); n != 2 {
		t.Errorf("uv 调用 %d 次，期望 2", n)
	}
	// a 被删除后，b 已就绪的环境照常使用，不必重建。
	mustRemove(t, filepath.Join(root, "python-app"))
	if r := ensure(t, b, false); r.EnvDir != rb.EnvDir {
		t.Errorf("a 删除后 b 应继续用自己的环境: %s", r.EnvDir)
	}
}

func TestEnsureEnvForeignSyncFailureKeepsOldEnv(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	root := t.TempDir()
	a := managedOpts(t, uv, newApp(t, root, "a"))
	ra := ensure(t, a, true)
	before := snapshotTree(t, ra.EnvDir)
	b := a
	b.PythonDir = newApp(t, root, "b")
	t.Setenv(modeEnv, "fail")
	if _, err := EnsureEnv(context.Background(), b); !errors.Is(err, ErrSync) {
		t.Fatalf("期望 ErrSync，得到 %v", err)
	}
	if after := snapshotTree(t, ra.EnvDir); after != before {
		t.Errorf("同步失败不得破坏另一份程序的环境:\n前:\n%s\n后:\n%s", before, after)
	}
	if ents, _ := os.ReadDir(filepath.Dir(ra.EnvDir)); len(ents) != 1 {
		t.Errorf("失败的新环境应被删除: %v", ents)
	}
}

// pyvenv.cfg 异常一律按未就绪处理：旧目录原样保留，另建可用环境，之后幂等；该环境自己再损坏也能自愈。
func TestEnsureEnvBadPyvenvCfg(t *testing.T) {
	cases := []struct {
		name string
		cfg  func(home string) string // 返回值写入 pyvenv.cfg
	}{
		{"空文件", func(string) string { return "" }},
		{"没有 home", func(string) string { return "version_info = 3.12.16\n" }},
		{"home 为空", func(string) string { return "home =\n" }},
		{"相对路径", func(string) string { return "home = python\n" }},
		{"重复 home", func(h string) string { return "home = " + h + "\nhome = " + h + "\n" }},
		{"重复 home（大小写不同）", func(h string) string { return "home = " + h + "\nHOME=" + h + "\n" }},
		{"没有等号", func(h string) string { return "home " + h + "\n" }},
		{"非 UTF-8", func(h string) string { return "home = " + h + "\nprompt = \xff\xfe\n" }},
		{"超过大小上限", func(h string) string { return "home = " + h + "\n" + strings.Repeat("#", 1<<17) }},
	}
	run := func(name string, damage func(t *testing.T, o Options, envDir string)) {
		t.Run(name, func(t *testing.T) {
			testsandbox.New(t)
			uv, _ := useFakeUV(t, "ok")
			o := managedOpts(t, uv, newApp(t, t.TempDir(), "app"))
			r1 := ensure(t, o, true)
			damage(t, o, r1.EnvDir)
			r2 := ensure(t, o, true)
			if r2.EnvDir == r1.EnvDir {
				t.Error("无法确认旧环境是否在用，不应原地重建")
			}
			if _, err := os.Lstat(filepath.Join(r1.EnvDir, MarkerName)); err != nil {
				t.Errorf("旧环境应原样保留: %v", err)
			}
			ensure(t, o, false)
			damage(t, o, r2.EnvDir)
			if r3 := ensure(t, o, true); r3.EnvDir != r2.EnvDir {
				t.Errorf("专用目录损坏后应在原处重建: %s → %s", r2.EnvDir, r3.EnvDir)
			}
			ensure(t, o, false)
		})
	}
	for _, c := range cases {
		run(c.name, func(t *testing.T, o Options, envDir string) {
			writeFile(t, filepath.Join(envDir, "pyvenv.cfg"), c.cfg(fakeHome(o.PythonDir)))
		})
	}
	run("缺失", func(t *testing.T, _ Options, envDir string) { mustRemove(t, filepath.Join(envDir, "pyvenv.cfg")) })
	run("是目录", func(t *testing.T, _ Options, envDir string) {
		p := filepath.Join(envDir, "pyvenv.cfg")
		mustRemove(t, p)
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	})
	run("是符号链接", func(t *testing.T, _ Options, envDir string) {
		p := filepath.Join(envDir, "pyvenv.cfg")
		moved := filepath.Join(t.TempDir(), "cfg")
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, moved, string(b))
		mustRemove(t, p)
		if err := os.Symlink(moved, p); err != nil {
			t.Skipf("当前环境不能创建符号链接: %v", err)
		}
	})
}

// 这些写法都指向当前内置 Python，必须幂等跳过。
func TestEnsureEnvEquivalentHomeIsReady(t *testing.T) {
	check := func(name string, prepare func(t *testing.T, o *Options, envDir string)) {
		t.Run(name, func(t *testing.T) {
			testsandbox.New(t)
			uv, _ := useFakeUV(t, "ok")
			o := managedOpts(t, uv, newApp(t, t.TempDir(), "App"))
			r := ensure(t, o, true)
			prepare(t, &o, r.EnvDir)
			ensure(t, o, false)
		})
	}
	check("CRLF、无空格与键名大写", func(t *testing.T, o *Options, envDir string) {
		writeFile(t, filepath.Join(envDir, "pyvenv.cfg"), "# 注释\r\nHOME="+fakeHome(o.PythonDir)+"\r\nprompt = a=b\r\n")
	})
	check("PythonDir 经符号链接给出", func(t *testing.T, o *Options, _ string) {
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(filepath.Dir(o.PythonDir), link); err != nil {
			t.Skipf("当前环境不能创建符号链接: %v", err)
		}
		o.PythonDir = filepath.Join(link, "python")
	})
	check("home 经符号链接给出", func(t *testing.T, o *Options, envDir string) {
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(filepath.Dir(o.PythonDir), link); err != nil {
			t.Skipf("当前环境不能创建符号链接: %v", err)
		}
		setHome(t, envDir, fakeHome(filepath.Join(link, "python")))
	})
	if runtime.GOOS == "windows" {
		check("大小写不同", func(t *testing.T, o *Options, envDir string) {
			setHome(t, envDir, strings.ToUpper(fakeHome(o.PythonDir)))
		})
		check(`\\?\ 前缀`, func(t *testing.T, o *Options, envDir string) {
			setHome(t, envDir, `\\?\`+fakeHome(o.PythonDir))
		})
	}
}

// PythonDir 里的链接指向目录之外：真实位置不属于当前内置 Python。
func TestEnsureEnvHomeEscapingViaSymlinkIsForeign(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	root := t.TempDir()
	o := managedOpts(t, uv, newApp(t, root, "app"))
	r1 := ensure(t, o, true)
	other := newApp(t, root, "other")
	link := filepath.Join(o.PythonDir, "zz-link")
	if err := os.Symlink(filepath.Join(other, "cpython-3.12.16-fake"), link); err != nil {
		t.Skipf("当前环境不能创建符号链接: %v", err)
	}
	home := link
	if runtime.GOOS != "windows" {
		home = filepath.Join(link, "bin")
	}
	setHome(t, r1.EnvDir, home)
	if r2 := ensure(t, o, true); r2.EnvDir == r1.EnvDir {
		t.Error("应视为另一份 Python 的环境，另建目录")
	}
}

// 未指定内置 Python 时 uv 可以用系统 Python：只要它还在就幂等跳过，移除后重建。
func TestEnsureEnvSystemPython(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	sys := filepath.Join(t.TempDir(), "sys")
	t.Setenv(systemPythonEnv, sys)
	o := baseOpts(t, uv)
	r1 := ensure(t, o, true)
	ensure(t, o, false)
	mustRemove(t, sys)
	if r2 := ensure(t, o, true); r2.EnvDir != r1.EnvDir {
		t.Errorf("系统 Python 已移除，应在原目录重建: %s → %s", r1.EnvDir, r2.EnvDir)
	}
	ensure(t, o, false)
}

// uv 退出码为 0、解释器也在，但环境没有指向当前内置 Python：必须失败，不能写完成标记（否则下次又判未就绪，反复重建）。
func TestEnsureEnvVerifiesPythonAfterSync(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	o := managedOpts(t, uv, newApp(t, t.TempDir(), "app"))
	t.Setenv(systemPythonEnv, filepath.Join(t.TempDir(), "sys"))
	_, err := EnsureEnv(context.Background(), o)
	if !errors.Is(err, ErrSync) || !strings.Contains(err.Error(), "Python") {
		t.Fatalf("期望 ErrSync，得到 %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(o.DataDir, "venvs")); len(ents) != 0 {
		t.Errorf("失败后不应留下环境: %v", ents)
	}
}

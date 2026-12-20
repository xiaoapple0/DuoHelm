package supervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// 这些测试覆盖 Options.VenvDir / LaunchSpec.VenvDir（Issue #87 P8.1b）：环境目录与插件目录分离，
// 为空时保持 <插件目录>/.venv 的原有行为。全部离线、不启动真实 Python。

// writeStubPython 在 venvDir 内按平台约定放一个占位解释器文件并返回其路径。
func writeStubPython(t *testing.T, venvDir string) string {
	t.Helper()
	py := venvInterpreter(venvDir, runtime.GOOS)
	if err := os.MkdirAll(filepath.Dir(py), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(py, []byte("stub"), 0o700); err != nil {
		t.Fatal(err)
	}
	return py
}

func TestDefaultCommandBuilderWithVenvDir(t *testing.T) {
	m := mustManifest(t, fixtureManifest)

	t.Run("使用 VenvDir 内的解释器而不是插件目录的 .venv", func(t *testing.T) {
		pluginDir := t.TempDir()
		writeStubPython(t, filepath.Join(pluginDir, ".venv")) // 干扰项：旧位置有解释器，也不得被选中
		venvDir := filepath.Join(t.TempDir(), "venvs", "cn.test.x-abc")
		py := writeStubPython(t, venvDir)
		cmd, err := DefaultCommandBuilder(LaunchSpec{PluginDir: pluginDir, VenvDir: venvDir, Manifest: m})
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Path != py && cmd.Args[0] != py {
			t.Errorf("命令 = %v，期望 VenvDir 内的解释器 %s", cmd.Args, py)
		}
		if got := strings.Join(cmd.Args[1:], " "); got != "-m duohelm_sim_echo" {
			t.Errorf("参数 = %q，期望 -m duohelm_sim_echo", got)
		}
		if cmd.Dir != pluginDir {
			t.Errorf("cmd.Dir = %q，期望仍是插件目录 %q", cmd.Dir, pluginDir)
		}
	})
	t.Run("VenvDir 缺解释器是永久错误，提示 plugin setup 而不是旧位置，且不回退到插件目录 .venv", func(t *testing.T) {
		pluginDir := t.TempDir()
		writeStubPython(t, filepath.Join(pluginDir, ".venv"))
		venvDir := filepath.Join(t.TempDir(), "empty-venv")
		_, err := DefaultCommandBuilder(LaunchSpec{PluginDir: pluginDir, VenvDir: venvDir, Manifest: m})
		if err == nil || !isPermanent(err) {
			t.Fatalf("期望永久错误（不得回退到插件目录的 .venv），实际 %v", err)
		}
		if !strings.Contains(err.Error(), "plugin setup") || !strings.Contains(err.Error(), venvDir) {
			t.Errorf("错误应提示 duohelm plugin setup 并指出环境目录 %s：%v", venvDir, err)
		}
	})
	t.Run("VenvDir 的解释器路径是目录是永久错误", func(t *testing.T) {
		venvDir := t.TempDir()
		if err := os.MkdirAll(venvInterpreter(venvDir, runtime.GOOS), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := DefaultCommandBuilder(LaunchSpec{PluginDir: t.TempDir(), VenvDir: venvDir, Manifest: m}); !isPermanent(err) {
			t.Fatalf("期望永久错误，实际 %v", err)
		}
	})
	t.Run("相对 VenvDir 转成绝对路径", func(t *testing.T) {
		base := t.TempDir()
		t.Chdir(base)
		py := writeStubPython(t, filepath.Join(base, "rel-venv"))
		cmd, err := DefaultCommandBuilder(LaunchSpec{PluginDir: t.TempDir(), VenvDir: "rel-venv", Manifest: m})
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(cmd.Path) || filepath.Base(cmd.Path) != filepath.Base(py) {
			t.Errorf("命令路径 %q 应是绝对路径并指向解释器", cmd.Path)
		}
	})
	t.Run("venvInterpreter 路径随平台", func(t *testing.T) {
		if got := venvInterpreter("v", "windows"); got != filepath.Join("v", "Scripts", "python.exe") {
			t.Errorf("windows 路径 = %q", got)
		}
		if got := venvInterpreter("v", "darwin"); got != filepath.Join("v", "bin", "python") {
			t.Errorf("darwin 路径 = %q", got)
		}
	})
}

func TestNewRejectsBlankVenvDir(t *testing.T) {
	for _, v := range []string{" ", "\t\n"} {
		if _, err := New(Options{PluginDir: t.TempDir(), VenvDir: v}); err == nil || !strings.Contains(err.Error(), "VenvDir") {
			t.Errorf("VenvDir=%q 应被拒绝，实际 %v", v, err)
		}
	}
	if _, err := New(Options{PluginDir: t.TempDir()}); err != nil {
		t.Errorf("VenvDir 留空应合法: %v", err)
	}
}

// Options.VenvDir 必须原样交给 CommandBuilder（LaunchSpec.VenvDir）：这是自定义构造器与默认构造器共同依赖的接线。
func TestSupervisorPassesVenvDirToBuilder(t *testing.T) {
	for _, tc := range []struct{ name, venvDir string }{{"留空", ""}, {"显式", filepath.Join(os.TempDir(), "some-venv")}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "")
			var (
				mu   sync.Mutex
				seen []string
			)
			inner := f.builderFor("active")
			o := f.opts("active")
			o.VenvDir = tc.venvDir
			o.CommandBuilder = func(spec LaunchSpec) (*exec.Cmd, error) {
				mu.Lock()
				seen = append(seen, spec.VenvDir)
				mu.Unlock()
				return inner(spec)
			}
			s := f.newSupervisor(o)
			if err := s.Start(); err != nil {
				t.Fatal(err)
			}
			f.waitState(s, StateActive)
			mu.Lock()
			defer mu.Unlock()
			if len(seen) == 0 || seen[0] != tc.venvDir {
				t.Errorf("LaunchSpec.VenvDir = %q，期望 %q", seen, tc.venvDir)
			}
		})
	}
}

// 拉起插件的子进程环境必须强制 PYTHONDONTWRITEBYTECODE=1（Issue #151 U0）：安装目录只读、macOS .app 签名封印不被运行期写入破坏。
// 宿主环境里已有的同名变量（含显式 =0 与大小写不同的写法）不得与它并存或覆盖它。
func TestDefaultCommandBuilderDisablesBytecodeCache(t *testing.T) {
	t.Setenv("PYTHONDONTWRITEBYTECODE", "0")
	m := mustManifest(t, fixtureManifest)
	pluginDir := t.TempDir()
	writeStubPython(t, filepath.Join(pluginDir, ".venv"))
	cmd, err := DefaultCommandBuilder(LaunchSpec{PluginDir: pluginDir, Manifest: m})
	if err != nil {
		t.Fatal(err)
	}
	has := map[string]bool{}
	for _, kv := range cmd.Env {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "PYTHONDONTWRITEBYTECODE") && v != "1" {
			t.Errorf("子进程环境含非 1 的 %q", kv)
		}
		has[kv] = true
	}
	for _, want := range []string{"PYTHONDONTWRITEBYTECODE=1", "PYTHONUNBUFFERED=1", "PYTHONUTF8=1"} {
		if !has[want] {
			t.Errorf("子进程环境缺少 %q", want)
		}
	}
}

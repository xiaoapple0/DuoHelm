package pyenv

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func uvName() string {
	if runtime.GOOS == "windows" {
		return "uv.exe"
	}
	return "uv"
}

// installFakeAs 把测试二进制复制成 dir/<name>（可执行），模拟一个 uv。
func installFakeAs(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, name)
	copyFile(t, dst, selfExe(t), 0o755)
	return dst
}

func TestResolveUVExplicit(t *testing.T) {
	testsandbox.New(t)
	t.Setenv(fakeEnv, "1")
	bin := installFakeAs(t, t.TempDir(), uvName())
	got, err := ResolveUV(bin, "", false)
	if err != nil {
		t.Fatalf("ResolveUV: %v", err)
	}
	if got.Path != bin || got.Version != "0.13.9" {
		t.Fatalf("得到 %+v，期望 Path=%s Version=0.13.9", got, bin)
	}
}

func TestResolveUVPriorityAndNoFallback(t *testing.T) {
	testsandbox.New(t)
	t.Setenv(fakeEnv, "1")
	exeDir := t.TempDir()
	bundled := installFakeAs(t, exeDir, uvName())

	// 随附 uv 在显式路径缺省时被采用。
	got, err := ResolveUV("", exeDir, false)
	if err != nil || got.Path != bundled {
		t.Fatalf("随附 uv: got=%+v err=%v", got, err)
	}
	// 显式路径优先于随附 uv。
	explicit := installFakeAs(t, t.TempDir(), uvName())
	if got, err = ResolveUV(explicit, exeDir, false); err != nil || got.Path != explicit {
		t.Fatalf("显式路径应优先: got=%+v err=%v", got, err)
	}
	// 显式路径不可用：直接报错，不得静默回退到随附 uv。
	if _, err = ResolveUV(filepath.Join(t.TempDir(), "nope"), exeDir, true); err == nil {
		t.Fatal("显式路径不存在时应返回错误，而不是回退到随附 uv")
	}
}

func TestResolveUVPATHOnlyWhenAllowed(t *testing.T) {
	testsandbox.New(t)
	t.Setenv(fakeEnv, "1")
	pathDir := t.TempDir()
	installFakeAs(t, pathDir, uvName())
	t.Setenv("PATH", pathDir)

	if _, err := ResolveUV("", t.TempDir(), false); err == nil {
		t.Fatal("lookPATH=false 时不得查 PATH")
	}
	got, err := ResolveUV("", t.TempDir(), true)
	if err != nil {
		t.Fatalf("lookPATH=true: %v", err)
	}
	if filepath.Dir(got.Path) != pathDir {
		t.Fatalf("应来自 PATH 目录 %s，得到 %s", pathDir, got.Path)
	}
}

func TestResolveUVBundledBrokenIsFatal(t *testing.T) {
	testsandbox.New(t)
	t.Setenv(fakeEnv, "1")
	pathDir := t.TempDir()
	installFakeAs(t, pathDir, uvName())
	t.Setenv("PATH", pathDir)

	// exeDir 里有 uv 但版本无法解析：必须报错，不得回退到 PATH 里的好 uv。
	exeDir := t.TempDir()
	installFakeAs(t, exeDir, uvName())
	t.Setenv(versionEnv, "not uv at all")
	if _, err := ResolveUV("", exeDir, true); err == nil || !strings.Contains(err.Error(), "解析版本") {
		t.Fatalf("随附 uv 版本无法解析应报错且不回退，得到 %v", err)
	}
}

func TestResolveUVRejects(t *testing.T) {
	testsandbox.New(t)
	t.Setenv(fakeEnv, "1")
	t.Run("目录", func(t *testing.T) {
		if _, err := ResolveUV(t.TempDir(), "", false); err == nil {
			t.Fatal("目录不是 uv")
		}
	})
	t.Run("垃圾版本输出", func(t *testing.T) {
		bin := installFakeAs(t, t.TempDir(), uvName())
		t.Setenv(versionEnv, "uv banana")
		if _, err := ResolveUV(bin, "", false); err == nil {
			t.Fatal("版本无法解析应失败")
		}
	})
	t.Run("非 uv 的程序（--version 非零退出）", func(t *testing.T) {
		bin := installFakeAs(t, t.TempDir(), uvName())
		// 不设 fakeEnv：测试二进制按 go test 的方式运行并拒绝未知参数，退出码非零。
		t.Setenv(fakeEnv, "")
		if _, err := ResolveUV(bin, "", false); err == nil {
			t.Fatal("--version 失败应报错")
		}
	})
	t.Run("无可执行权限", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows 没有 POSIX 可执行位；可执行性由实际运行 --version 判定")
		}
		bin := installFakeAs(t, t.TempDir(), "uv")
		if err := os.Chmod(bin, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveUV(bin, "", false); err == nil || !strings.Contains(err.Error(), "可执行权限") {
			t.Fatalf("应因缺少可执行权限失败，得到 %v", err)
		}
	})
	t.Run("什么都没有", func(t *testing.T) {
		if _, err := ResolveUV("", t.TempDir(), false); err == nil {
			t.Fatal("没有任何候选应失败")
		}
	})
}

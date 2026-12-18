//go:build !windows

package remote

import (
	"os"
	"path/filepath"
	"testing"
)

// assertPrivateTree 断言目录是 0700、里面的普通文件都是 0600（没有任何组或其他用户的权限位）。
func assertPrivateTree(t *testing.T, dir string) {
	t.Helper()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("%s 权限 %#o，期望 0700", dir, fi.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatalf("%s 里没有文件，断言本身失效", dir)
	}
	for _, en := range entries {
		info, err := en.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s 权限 %#o，期望 0600", filepath.Join(dir, en.Name()), info.Mode().Perm())
		}
	}
}

func widenDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func makeWideDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	widenDir(t, dir) // 排除 umask 的影响
}

func widenFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

// 子目录是符号链接时拒绝（即使链接目标本身权限正确）。
func TestAutoCARejectsSymlinkedDir(t *testing.T) {
	e := newAutoEnv(t)
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, e.dir); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	if _, err := NewTLS(e.opts("127.0.0.1:8443")); err == nil {
		t.Fatal("符号链接目录应被拒绝")
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatal("不应通过符号链接写入文件")
	}
}

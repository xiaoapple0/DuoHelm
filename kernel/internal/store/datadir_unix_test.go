//go:build !windows

package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestPrepareDataDirRejectsWiderPermissionsWithoutChangingThem(t *testing.T) {
	sb := testsandbox.New(t)
	for _, mode := range []os.FileMode{0o755, 0o750, 0o770, 0o701} {
		dir := filepath.Join(sb.Root, "d"+mode.String())
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if err := prepareDataDir(dir, os.Getuid()); !errors.Is(err, ErrDataDir) {
			t.Errorf("%#o 应被拒绝: %v", mode, err)
		}
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%#o：权限不得被自动修改，现在是 %v (%v)", mode, fi.Mode().Perm(), err)
		}
	}
}

func TestPrepareDataDirRequiresExactly0700(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "narrow")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := prepareDataDir(dir, os.Getuid()); !errors.Is(err, ErrDataDir) {
		t.Errorf("0500 不是 0700，应被拒绝: %v", err)
	}
}

func TestPrepareDataDirRejectsForeignOwner(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "owned")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := prepareDataDir(dir, os.Getuid()); err != nil {
		t.Fatalf("属主与权限都对应通过: %v", err)
	}
	if err := prepareDataDir(dir, os.Getuid()+1); !errors.Is(err, ErrDataDir) {
		t.Errorf("属主不符应被拒绝: %v", err)
	}
}

func TestPrepareDataDirCreatesWith0700(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "newparent", "data")
	if err := prepareDataDir(dir, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("新建目录权限 = %v (%v)，期望 0700", fi.Mode().Perm(), err)
	}
}

func TestPrepareDataDirFailsOnUnknownState(t *testing.T) {
	// 上级目录不可搜索时 Lstat 返回权限错误而不是“不存在”：必须报错，不能当作“不存在”去创建。
	if os.Getuid() == 0 {
		t.Skip("root 不受目录权限约束，无法构造 Lstat 权限错误")
	}
	sb := testsandbox.New(t)
	parent := filepath.Join(sb.Root, "locked")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	if err := prepareDataDir(filepath.Join(parent, "data"), os.Getuid()); !errors.Is(err, ErrDataDir) {
		t.Errorf("状态未知应报错: %v", err)
	}
}

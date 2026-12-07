//go:build !windows

package pluginipc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyPrivateDirRejectsUnsafeOnPOSIX(t *testing.T) {
	root := t.TempDir()

	loose := filepath.Join(root, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verifyPrivateDir(loose, os.Getuid()); !errors.Is(err, ErrUnsafeDir) {
		t.Errorf("0755 目录应被拒绝: %v", err)
	}

	priv := filepath.Join(root, "priv")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := verifyPrivateDir(priv, os.Getuid()); err != nil {
		t.Errorf("0700 且属主正确应通过: %v", err)
	}
	// 属主不是“当前用户”：用错的 uid 模拟别人抢占的目录。
	if err := verifyPrivateDir(priv, os.Getuid()+1); !errors.Is(err, ErrUnsafeDir) {
		t.Errorf("属主不符应被拒绝: %v", err)
	}

	// 符号链接占位：指向合规的 0700 目录也必须拒绝。
	link := filepath.Join(root, "link")
	if err := os.Symlink(priv, link); err != nil {
		t.Fatal(err)
	}
	if err := verifyPrivateDir(link, os.Getuid()); !errors.Is(err, ErrUnsafeDir) {
		t.Errorf("符号链接应被拒绝: %v", err)
	}
}

// 创建后属主检查失败时，刚建的目录被摘除，不留残留。
func TestPrivateDirWrongOwnerIsRemoved(t *testing.T) {
	base := t.TempDir()
	opt := dirOptions{getuid: func() int { return os.Getuid() + 1 }}
	if _, err := newPrivateDir(base, TransportTCP, opt); !errors.Is(err, ErrUnsafeDir) {
		t.Fatalf("属主不符应返回 ErrUnsafeDir: %v", err)
	}
	ents, err := os.ReadDir(base)
	if err != nil || len(ents) != 0 {
		t.Fatalf("失败后不应留下目录: %v %v", ents, err)
	}
}

// 即使进程 umask 很宽松，私有目录仍然是 0700。
func TestPrivateDirIs0700(t *testing.T) {
	d, err := NewPrivateDir(t.TempDir(), TransportTCP)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	fi, err := os.Lstat(d.Path())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("权限 %#o，期望 0700", fi.Mode().Perm())
	}
}

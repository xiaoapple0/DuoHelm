//go:build !windows

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRejectsSymlinkLockFile(t *testing.T) {
	dir := sandboxDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere.lock")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, LockFileName)); err != nil {
		t.Fatal(err)
	}
	_, err := open(context.Background(), dir, options{migrations: emptyMigrations()})
	if !errors.Is(err, ErrDataDir) {
		t.Fatalf("锁文件是符号链接，Open 错误 = %v，期望 ErrDataDir", err)
	}
}

//go:build !windows

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 锁文件是符号链接（指向已有文件，或悬空）时必须被拒绝：否则锁会落到数据目录之外，
// 悬空链接还会在 O_CREATE 时于目录之外创建文件。
func TestOpenRejectsSymlinkLockFile(t *testing.T) {
	cases := []struct {
		name   string
		target func(t *testing.T) string
	}{
		{"指向已有文件", func(t *testing.T) string {
			target := filepath.Join(t.TempDir(), "elsewhere.lock")
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return target
		}},
		{"悬空符号链接", func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "dangling.lock") // 不创建
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := sandboxDir(t)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o700); err != nil { // 不受 umask 影响，保证失败只可能来自锁文件校验
				t.Fatal(err)
			}
			target := tc.target(t)
			if err := os.Symlink(target, filepath.Join(dir, LockFileName)); err != nil {
				t.Fatal(err)
			}
			_, err := open(context.Background(), dir, options{migrations: emptyMigrations()})
			if !errors.Is(err, ErrDataDir) {
				t.Fatalf("锁文件是符号链接，Open 错误 = %v，期望 ErrDataDir", err)
			}
			if !strings.Contains(err.Error(), "锁文件") {
				t.Errorf("错误应来自锁文件校验而不是目录校验，实际 %q", err)
			}
			if _, statErr := os.Lstat(target); tc.name == "悬空符号链接" && statErr == nil {
				t.Errorf("悬空链接的目标不应被创建: %s", target)
			}
		})
	}
}

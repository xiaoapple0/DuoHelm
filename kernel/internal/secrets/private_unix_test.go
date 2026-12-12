//go:build !windows

package secrets

import (
	"os"
	"testing"
)

// mkPrivateDir 新建仅本人可访问的目录（POSIX 上 0700，显式 chmod 不受 umask 影响）。
func mkPrivateDir(t testing.TB, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

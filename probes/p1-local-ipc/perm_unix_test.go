//go:build !windows

package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// checkPrivate 的 POSIX 判定：只有“0700 非符号链接目录 + 当前用户属主 + 0600 socket”才通过。
func TestCheckPrivate(t *testing.T) {
	mk := func(dirMode, sockMode os.FileMode) (dir, sock string) {
		base := t.TempDir()
		dir = filepath.Join(base, "d")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		sock = filepath.Join(dir, "s.sock")
		l, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		l.(*net.UnixListener).SetUnlinkOnClose(false)
		t.Cleanup(func() { _ = l.Close() })
		if err := os.Chmod(sock, sockMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, dirMode); err != nil {
			t.Fatal(err)
		}
		return dir, sock
	}
	dir, sock := mk(0o700, 0o600)
	if err := checkPrivate(dir, sock); err != nil {
		t.Fatalf("0700 目录 + 0600 socket 应通过：%v", err)
	}
	if err := checkPrivate(dir, ""); err != nil {
		t.Fatalf("仅校验目录（TCP）应通过：%v", err)
	}
	// 回归：bind 在 umask 0o077 下创建的 socket 是 0700，必须显式 chmod 才满足 0600，探针不得把 0700 当合规。
	dir, sock = mk(0o700, 0o700)
	if checkPrivate(dir, sock) == nil {
		t.Error("0700 的 socket 应被拒绝")
	}
	dir, sock = mk(0o700, 0o660)
	if checkPrivate(dir, sock) == nil {
		t.Error("0660 的 socket 应被拒绝")
	}
	dir, sock = mk(0o755, 0o600)
	if checkPrivate(dir, sock) == nil {
		t.Error("0755 的目录应被拒绝")
	}
	dir, _ = mk(0o700, 0o600)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("无法创建符号链接：%v", err)
	}
	if checkPrivate(link, "") == nil {
		t.Error("符号链接目录应被拒绝")
	}
	if checkPrivate(filepath.Join(dir, "missing"), "") == nil {
		t.Error("不存在的目录应被拒绝")
	}
	// 普通文件冒充 socket
	f := filepath.Join(dir, "plain")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if checkPrivate(dir, f) == nil {
		t.Error("非 socket 文件应被拒绝")
	}
}

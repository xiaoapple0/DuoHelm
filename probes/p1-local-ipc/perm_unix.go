//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

// checkPrivate 校验私有目录与 socket 的 POSIX 属性：目录非符号链接、0700、属主为当前用户；socket 为 0600。
func checkPrivate(dir, sock string) error {
	di, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if di.Mode()&os.ModeSymlink != 0 || !di.IsDir() {
		return fmt.Errorf("%s 不是普通目录（可能是符号链接）", dir)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		return fmt.Errorf("私有目录权限 %#o，期望 0700", perm)
	}
	if st, ok := di.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("私有目录属主不是当前用户")
	}
	if sock == "" {
		return nil
	}
	si, err := os.Lstat(sock)
	if err != nil {
		return err
	}
	if si.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s 不是 socket 文件（模式 %v）", sock, si.Mode())
	}
	if perm := si.Mode().Perm(); perm != 0o600 {
		return fmt.Errorf("socket 权限 %#o，期望 0600（服务端绑定后未显式 chmod 0600；bind 在 umask 0o077 下只给 0700）", perm)
	}
	return nil
}

const permChecked = true

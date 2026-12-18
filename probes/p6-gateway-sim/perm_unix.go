//go:build !windows

package main

import "os"

// mkPrivateDir 新建仅本人可访问的目录（0700，显式 chmod 不受 umask 影响）：口令文件必须放在这样的目录里。
func mkPrivateDir(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	return os.Chmod(path, 0o700)
}

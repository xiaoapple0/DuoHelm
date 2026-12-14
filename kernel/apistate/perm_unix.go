//go:build !windows

package apistate

import (
	"fmt"
	"os"
)

// restrictFile 显式把文件收紧到 0600，不依赖 umask 与 CreateTemp 的默认行为。
func restrictFile(f *os.File) error { return f.Chmod(0o600) }

// checkFilePerm 要求没有任何组或其他用户的权限位（权限比 0600 宽即拒绝）。f 只供 Windows 实现按句柄校验 DACL，这里看 fi 的权限位。
func checkFilePerm(_ *os.File, fi os.FileInfo, name string) error {
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s 权限 %#o 比 0600 宽（不会自动修改，请重启内核或手动 chmod 600）", FileName, perm)
	}
	return nil
}

// syncDir 尽力 fsync 目录，让重命名落盘；失败不影响写入结果（文件内容已经 fsync）。
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

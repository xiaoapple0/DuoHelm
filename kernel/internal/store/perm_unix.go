//go:build !windows

package store

import (
	"fmt"
	"os"
	"syscall"
)

// currentUID 是当前进程的 uid；校验以参数传入，便于测试用假 uid 证明属主检查真的会拒绝。
func currentUID() int { return os.Getuid() }

// mkdirPrivate 新建 0700 目录（受 umask 约束，之后由 chmodPrivate 显式收紧）；已存在时返回 os.ErrExist，不修改它。
func mkdirPrivate(path string) error { return os.Mkdir(path, 0o700) }

// chmodPrivate 把目录显式收紧到 0700，不依赖 umask。
func chmodPrivate(path string) error { return os.Chmod(path, 0o700) }

// checkDirPerm 校验权限位恰为 0700 且属主等于 uid。权限更宽（或更窄）都报错，调用方不会自动修改。
func checkDirPerm(path string, fi os.FileInfo, uid int) error {
	if perm := fi.Mode().Perm(); perm != 0o700 {
		return fmt.Errorf("%s 权限 %#o，必须是 0700（不会自动修改，请手动 chmod 700）", path, perm)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("无法确认 %s 的属主", path)
	}
	if int(st.Uid) != uid {
		return fmt.Errorf("%s 的属主 uid %d 不是当前用户 %d", path, st.Uid, uid)
	}
	return nil
}

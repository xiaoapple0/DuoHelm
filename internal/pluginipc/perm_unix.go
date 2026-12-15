//go:build !windows

package pluginipc

import (
	"fmt"
	"os"
	"syscall"
)

// currentUID 是当前进程的 uid；dir.go 的校验以参数传入，便于测试用假 uid 证明属主检查真的会拒绝。
func currentUID() int { return os.Getuid() }

// mkdirTemp 是私有目录的默认创建函数：os.MkdirTemp 以 0700（经 umask）O_EXCL 创建、带随机名；之后由 chmodPrivate 显式收紧。
func mkdirTemp(parent, pattern string) (string, error) { return os.MkdirTemp(parent, pattern) }

// chmodPrivate 把目录显式收紧到 0700，不依赖 umask。
func chmodPrivate(path string) error { return os.Chmod(path, 0o700) }

// chmodSocket 把 socket 收紧到 0600。
func chmodSocket(path string) error { return os.Chmod(path, 0o600) }

// checkPerm 校验 POSIX 权限位恰为 0700 且属主等于 uid。
func checkPerm(path string, fi os.FileInfo, uid int) error {
	if perm := fi.Mode().Perm(); perm != 0o700 {
		return fmt.Errorf("%w: %s 权限 %#o，期望 0700", ErrUnsafeDir, path, perm)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: 无法确认 %s 的属主", ErrUnsafeDir, path)
	}
	if int(st.Uid) != uid {
		return fmt.Errorf("%w: %s 的属主 uid %d 不是当前用户 %d", ErrUnsafeDir, path, st.Uid, uid)
	}
	return nil
}

// posixFallbackDir 是 os.TempDir() 仍然过长时的最后候选。
const posixFallbackDir = "/tmp"

//go:build !windows

package store

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// lockFile 用 flock(LOCK_EX|LOCK_NB) 取排他锁。flock 锁属于“打开文件描述”而不是进程：
// 同一进程里对同一文件再 open 一次并 flock，同样会得到 EWOULDBLOCK，所以同进程二次打开也被拒。
// 锁文件由 os.OpenFile 以 O_CLOEXEC 打开，不会被 fork 出的子进程（如插件）继承而在内核退出后继续持锁。
func lockFile(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		runtime.KeepAlive(f) // Fd() 返回的是裸描述符，保证系统调用期间 f 不被终结器提前关闭
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EWOULDBLOCK), errors.Is(err, unix.EAGAIN): // 多数平台同值，显式并列
			return errWouldBlock
		default:
			return fmt.Errorf("flock: %w", err)
		}
	}
}

func unlockFile(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_UN)
		runtime.KeepAlive(f)
		if !errors.Is(err, unix.EINTR) {
			if err != nil {
				return fmt.Errorf("flock 解锁: %w", err)
			}
			return nil
		}
	}
}

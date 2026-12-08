//go:build windows

package store

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/windows"
)

// lockRange 是被锁定的字节范围：文件起始的 1 字节（可超出文件末尾）。锁文件本身不写入内容。
const lockRange = 1

// lockFile 用 LockFileEx(LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY) 取排他锁。
// Windows 的字节范围锁属于“文件句柄”：同一进程里另开一个句柄再加锁，同样会得到 ERROR_LOCK_VIOLATION，
// 所以同进程二次打开也被拒。Go 的 os.OpenFile 打开的句柄不可继承，不会被子进程带走。
func lockFile(f *os.File) error {
	ol := new(windows.Overlapped)
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, lockRange, 0, ol)
	runtime.KeepAlive(f) // Fd() 返回的是裸句柄，保证系统调用期间 f 不被终结器提前关闭
	switch {
	case err == nil:
		return nil
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return errWouldBlock
	default:
		return fmt.Errorf("LockFileEx: %w", err)
	}
}

func unlockFile(f *os.File) error {
	ol := new(windows.Overlapped)
	err := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, lockRange, 0, ol)
	runtime.KeepAlive(f)
	if err != nil {
		return fmt.Errorf("UnlockFileEx: %w", err)
	}
	return nil
}

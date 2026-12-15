//go:build windows

package pluginipc

import (
	"errors"

	"golang.org/x/sys/windows"
)

// isTransientReadError 识别 Windows 上读取刚被原子替换（或正被杀毒软件扫描）的文件时的短暂冲突：
// 共享冲突、锁冲突与拒绝访问。其他错误不重试。重试的有界性由 WaitReadyFile 的 ctx 保证。
func isTransientReadError(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

//go:build windows

package apistate

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// sharingRetryWindow 是删除或覆盖状态文件遇到共享冲突时愿意重试的总时长上限（变量只为让测试缩短超时路径）。
var sharingRetryWindow = 5 * time.Second

// sharingRetryInterval 是两次重试之间的间隔。
const sharingRetryInterval = 10 * time.Millisecond

// IsSharingConflict 报告 err 是否可能是“别的进程正打开着这个文件”造成的瞬时冲突，值得短暂重试。
// Go 的 os.Open 不带 FILE_SHARE_DELETE，所以别的进程恰好在 [Read] 状态文件时，删除、改名或覆盖它会以
// ERROR_SHARING_VIOLATION 或 ERROR_ACCESS_DENIED 失败。后者也可能是真正的权限错误，两者无法区分，因此重试必须有上限。
func IsSharingConflict(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// retrySharing 执行 op，遇到共享冲突时退避重试：读取方持有句柄的时间很短，放手后即可成功。
// 其他错误立即返回；超过 sharingRetryWindow 仍冲突就返回最后一次错误（不吞）。
func retrySharing(op func() error) error {
	deadline := time.Now().Add(sharingRetryWindow)
	for {
		err := op()
		if !IsSharingConflict(err) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(sharingRetryInterval)
	}
}

// removeStateFile 删除状态文件，对共享冲突做有界重试（例如 duohelm shutdown 的 WaitStopped 每 100ms 读一次）。
func removeStateFile(path string) error {
	return retrySharing(func() error { return os.Remove(path) })
}

// replaceStateFile 把写好的临时文件 tmp 重命名为 dst，覆盖已有文件，对共享冲突做有界重试
// （例如内核崩溃后残留的 api.json 正被 desktop 的 daemonctl 轮询读取）。重试期间 dst 保持原样。
func replaceStateFile(tmp, dst string) error {
	return retrySharing(func() error { return os.Rename(tmp, dst) })
}

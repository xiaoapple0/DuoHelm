//go:build windows

package apistate

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// removeRetryWindow 是删除状态文件遇到共享冲突时愿意重试的总时长上限（变量只为让测试缩短超时路径）。
var removeRetryWindow = 5 * time.Second

// removeRetryInterval 是两次重试之间的间隔。
const removeRetryInterval = 10 * time.Millisecond

// removeStateFile 删除状态文件，并对 Windows 上的共享冲突做有界重试。
// Go 的 os.Open 不带 FILE_SHARE_DELETE，所以别的进程（例如 duohelm shutdown 每 100ms 轮询 [Read] 的 WaitStopped）
// 恰好打开着 api.json 时，DeleteFile 会以 ERROR_SHARING_VIOLATION（有时是 ERROR_ACCESS_DENIED）失败；
// 读取方持有句柄的时间很短，退避重试即可删除成功。超过 removeRetryWindow 仍失败就返回最后一次错误（不吞）。
func removeStateFile(path string) error {
	deadline := time.Now().Add(removeRetryWindow)
	for {
		err := os.Remove(path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return err
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		if !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(removeRetryInterval)
	}
}

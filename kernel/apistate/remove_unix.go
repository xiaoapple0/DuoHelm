//go:build !windows

package apistate

import "os"

// removeStateFile 删除状态文件。POSIX 上打开中的文件可以直接 unlink，没有需要重试的共享冲突。
func removeStateFile(path string) error { return os.Remove(path) }

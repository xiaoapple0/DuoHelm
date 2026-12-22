//go:build !windows

package apistate

import "os"

// IsSharingConflict 在 POSIX 上恒为 false：打开中的文件可以直接 unlink 或被重命名覆盖，没有需要重试的共享冲突。
func IsSharingConflict(error) bool { return false }

// removeStateFile 删除状态文件。
func removeStateFile(path string) error { return os.Remove(path) }

// replaceStateFile 把写好的临时文件 tmp 重命名为 dst，覆盖已有文件。
func replaceStateFile(tmp, dst string) error { return os.Rename(tmp, dst) }

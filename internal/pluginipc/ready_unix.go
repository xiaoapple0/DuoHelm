//go:build !windows

package pluginipc

// isTransientReadError 在 POSIX 上没有需要重试的读取错误：重命名是原子的，不存在共享锁冲突。
func isTransientReadError(error) bool { return false }

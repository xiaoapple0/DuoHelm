//go:build windows

package secrets

import "io/fs"

// Windows 上 POSIX 权限位没有意义，且 os.Chmod 不设置 NTFS DACL，这里不检查（见包注释的已知限制）。
func checkPrivateFile(string, fs.FileInfo) error { return nil }

// Windows 不能对目录做 fsync，重命名依赖 NTFS 自身的日志。
func syncDir(string) {}

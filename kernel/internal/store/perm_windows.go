//go:build windows

package store

import "os"

// Windows 上 os.Chmod 与 umask 都不设置 NTFS DACL，POSIX 权限位与属主没有意义，这里不校验；
// 访问控制依赖用户私有的数据目录（见包文档“已知限制”）。
func currentUID() int { return -1 }

func chmodPrivate(string) error { return nil }

func checkDirPerm(string, os.FileInfo, int) error { return nil }

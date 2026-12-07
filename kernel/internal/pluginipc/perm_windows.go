//go:build windows

package pluginipc

import "os"

// Windows 上 os.Chmod 与 umask 都不设置 NTFS DACL，POSIX 权限位与属主没有意义，这里不校验；
// 访问控制依赖用户私有的临时目录与会话 Token，没有 POSIX 下 0700/0600 提供的额外隔离（见包文档）。
func currentUID() int { return -1 }

func chmodPrivate(string) error { return nil }

func chmodSocket(string) error { return nil }

func checkPerm(string, os.FileInfo, int) error { return nil }

// Windows 没有 /tmp 回退；空串表示无此候选。
const posixFallbackDir = ""

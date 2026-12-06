//go:build windows

package main

// Windows 上 os.Chmod 与 umask 都不设置 NTFS DACL，POSIX 权限位没有意义；这里只确认目录与 socket 存在，
// 并在报告里标明“权限位未校验”。真实的访问控制依赖用户私有的 %TEMP% 目录与会话 Token。
import "os"

func checkPrivate(dir, sock string) error {
	if _, err := os.Lstat(dir); err != nil {
		return err
	}
	if sock != "" {
		if _, err := os.Lstat(sock); err != nil {
			return err
		}
	}
	return nil
}

const permChecked = false

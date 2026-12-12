//go:build windows

package client

import "syscall"

// Windows 拨号被拒绝时返回的是 WSAECONNREFUSED（10061），不是 syscall.ECONNREFUSED。
func errnoConnRefused() error { return syscall.Errno(wsaeconnrefused) }

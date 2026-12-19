//go:build windows

package update

import "golang.org/x/sys/windows"

// rawCommandLine 返回进程收到的原始命令行（未经 CommandLineToArgv 拆分）。
func rawCommandLine() string { return windows.UTF16PtrToString(windows.GetCommandLine()) }

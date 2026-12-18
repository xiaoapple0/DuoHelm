//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"time"
)

// terminate 在 Windows 上没有可发给控制台子进程的优雅信号，返回错误让 stop 直接强杀。
func terminate(*os.Process) error { return os.ErrInvalid }

// takeSnapshot 经 PowerShell 的 CIM 列出全部进程（pid、ppid、命令行）。
func takeSnapshot() ([]procInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	script := `Get-CimInstance Win32_Process | ForEach-Object { "$($_.ProcessId) $($_.ParentProcessId) $($_.CommandLine)" }`
	out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		return nil, err
	}
	return parseSnapshot(string(out))
}

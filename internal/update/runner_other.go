//go:build !windows

package update

import "os/exec"

// applyVerbatim 在非 Windows 平台上是空操作：参数本来就以 argv 数组传递，不存在命令行转义问题。
func applyVerbatim(*exec.Cmd, Command) {}

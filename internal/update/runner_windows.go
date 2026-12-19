//go:build windows

package update

import (
	"os/exec"
	"strings"
	"syscall"
)

// applyVerbatim 在 Verbatim 命令上直接设置命令行：程序路径加引号，参数原样以空格连接，不做转义。
func applyVerbatim(cmd *exec.Cmd, c Command) {
	if !c.Verbatim {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + c.Path + `" ` + strings.Join(c.Args, " ")}
}

package main

import (
	"io"
	"os"

	"github.com/mattn/go-isatty"
)

// isTerminal 判断 r 是否是交互终端（update apply 的确认路径据此区分终端与管道 / 重定向）。
// 只有 *os.File 才可能是终端；Windows 上的 Git Bash / Cygwin 伪终端（mintty）也算终端。
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fd := f.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

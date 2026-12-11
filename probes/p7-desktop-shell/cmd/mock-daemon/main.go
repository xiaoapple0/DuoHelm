// mock-daemon 是探针 P7 的模拟内核，纯 Go、无 CGO。用法见 ../../README.md。
package main

import (
	"fmt"
	"os"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/mockdaemon"
)

func main() {
	if err := mockdaemon.Run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "mock-daemon:", err)
		os.Exit(1)
	}
}

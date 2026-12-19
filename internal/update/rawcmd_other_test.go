//go:build !windows

package update

import (
	"os"
	"strings"
)

// rawCommandLine 在非 Windows 平台上没有“原始命令行”的概念，退化为以空格连接的 argv；只有 Windows 专属用例会读取它。
func rawCommandLine() string { return strings.Join(os.Args, " ") }

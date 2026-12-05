// Command duohelm-gateway 是独立网关宿主的二进制入口。
package main

import (
	"fmt"
	"io"
	"os"
)

// version 由 M4 打包阶段用 -ldflags -X 注入真实版本，此前固定为 dev。
var version = "dev"

// run 执行一次命令行调用；args 不含程序名。目前只支持 --version，
// 其余输入一律返回错误且不向 stdout 写任何内容。
func run(args []string, stdout io.Writer) error {
	if len(args) == 1 && args[0] == "--version" {
		_, err := fmt.Fprintf(stdout, "duohelm-gateway %s\n", version)
		return err
	}
	return fmt.Errorf("不支持的参数 %q（目前只支持 --version）", args)
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "duohelm-gateway:", err)
		os.Exit(2)
	}
}

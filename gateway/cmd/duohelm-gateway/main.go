// Command duohelm-gateway 是独立网关宿主的二进制入口：跨机 mTLS 网关服务与同机的管理命令行。
//
// 命令行由 cobra 解析（见 cli.go），退出码：0 成功；1 运行期错误；2 用法错误；3 无法连接本机运行中的网关
// （未运行、状态文件非法、鉴权失败）。
//
//	duohelm-gateway --version
//	duohelm-gateway serve --listen <地址> [--data-dir <目录>] [--plugin-dir <目录>] [--heartbeat-timeout 15s]
//	duohelm-gateway pair [--ttl 5m] [--json]
//	duohelm-gateway unpair [--json]
//	duohelm-gateway status [--json]
//	duohelm-gateway guard [--max-per-minute N] [--json]
//	duohelm-gateway disable-execution | enable-execution
//
// 除 serve 外的子命令都是本机管理命令：读取 <数据目录>/gateway-api.json 连接同机网关的回环管理服务
// （gateway/internal/admin），没有任何跨机入口。
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// version 由 M4 打包阶段用 -ldflags -X 注入真实版本，此前固定为 dev。
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := execute(ctx, os.Args[1:], Env{Stdout: os.Stdout, Stderr: os.Stderr, Version: version})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "duohelm-gateway:", err)
		os.Exit(exitCode(err))
	}
}

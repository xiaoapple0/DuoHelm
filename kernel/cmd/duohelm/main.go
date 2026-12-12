// Command duohelm 是 DuoHelm 内核、CLI 与 TUI 共用的二进制入口。
//
// 目前支持两种调用：
//
//	duohelm --version
//	duohelm daemon --plugins-dir <目录> [--runtime-dir <目录>] [--data-dir <目录>]
//	               [--secrets-backend none|keyring|file] [--secrets-passphrase-file <路径>] [--api=false]
//
// daemon 在 M1 的插件托管之上装配 M2 的本地基础设施：打开数据目录与 SQLite 并校验审计链、按参数打开密钥库、写启动审计、
// 启动事件总线、全局急停与调度器（急停控制器是调度器的 Gate），再启用插件目录下的全部插件（`plugins.disabled` 中的除外），
// 最后默认启动控制 API（Connect，回环 + 会话 Token，写状态文件 api.json；--api=false 关闭）；
// 收到 SIGINT / SIGTERM 后先关闭控制 API，再按相反顺序有序停机（插件并发停用并清理进程树）。
// 正式的 CLI 子命令（cobra）与 TUI 属于后续里程碑，这里刻意不引入。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
)

// version 由 M4 打包阶段用 -ldflags -X 注入真实版本，此前固定为 dev。
var version = "dev"

// run 执行一次命令行调用；args 不含程序名。ctx 被取消表示收到停止请求（只有 daemon 会等待它）。
// 不认识的输入一律返回 usageError 且不向 stdout 写任何内容。
func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 1 && args[0] == "--version" {
		_, err := fmt.Fprintf(stdout, "duohelm %s\n", version)
		return err
	}
	if len(args) > 0 && args[0] == "daemon" {
		cfg, err := parseDaemonArgs(args[1:])
		if err != nil {
			return err
		}
		return runDaemon(ctx, cfg, slog.New(slog.NewTextHandler(stderr, nil)))
	}
	return usagef("不支持的参数 %q（目前支持 --version 与 daemon 子命令）", args)
}

func main() {
	ctx, stop := notifyShutdown(context.Background())
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "duohelm:", err)
		var u *usageError
		if errors.As(err, &u) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

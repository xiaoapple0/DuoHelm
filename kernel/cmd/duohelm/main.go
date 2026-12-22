// Command duohelm 是 DuoHelm 内核、CLI 与 TUI 共用的二进制入口。
//
// 命令行由 kernel/cli（cobra）解析，本包只负责把它与 daemon 的实现接起来并统一退出码：
//
//	duohelm --version
//	duohelm daemon --plugins-dir <目录> [--runtime-dir <目录>] [--data-dir <目录>]
//	               [--secrets-backend none|keyring|file] [--secrets-passphrase-file <路径>] [--api=false]
//	               [--auto-setup-venv [--uv-bin <路径>] [--wheel-dir <目录>] [--python-dir <目录>] [--offline-venv]]   （Issue #87 P8.1b：拉起前自动准备插件环境；--python-dir 是 P8.3a-1：随包内置的受管 Python）
//	duohelm status [--data-dir <目录>] [--json]
//	duohelm plugin list|start|stop|pause <插件名> | task list|runs <任务ID> | audit tail|verify   （M3.4b，见 kernel/cli）
//	duohelm plugin setup <插件目录名>|--all --plugins-dir <目录> [--uv-bin <路径>] [--wheel-dir <目录>] [--python-dir <目录>] [--offline]   （Issue #87 P8.1b，见 kernel/cli）
//	duohelm halt [--reason 文本] | resume [--reason 文本] [--yes] | events [--topic 前缀]...         （M3.4c，见 kernel/cli）
//	duohelm gateway list | pair --name <名> --addr <host:port> --code <配对码> [--fingerprint <指纹>] | unpair <网关ID>   （G3b-2，见 kernel/cli）
//	duohelm update check|apply [--manifest-url <URL>|--offline-dir <目录>] [--pubkey-file <文件>] [--yes]   （Issue #87 P8.2c，见 kernel/cli）
//	duohelm tui [--data-dir <目录>]                                                              （M3.5a / M3.5b，见 kernel/tui）
//
// daemon 的参数仍由 [parseDaemonArgs] 解析（cobra 子命令设置了 DisableFlagParsing，原始参数原样交给它），
// 必须写在 daemon 之后；status 等客户端子命令经 kernel/client 读取 <数据目录>/api.json 连接内核。
// 退出码：0 成功；1 运行期错误；2 用法错误；3 无法连接内核（见 cli.ExitCode）；4 daemon 的数据目录已被另一个实例占用（见 exitCode）。
//
// daemon 在 M1 的插件托管之上装配 M2 的本地基础设施：打开数据目录与 SQLite 并校验审计链、按参数打开密钥库、写启动审计、
// 启动事件总线、全局急停与调度器（急停控制器是调度器的 Gate），再启用插件目录下的全部插件（`plugins.disabled` 中的除外），
// 最后默认启动控制 API（Connect，回环 + 会话 Token，写状态文件 api.json；--api=false 关闭）；
// 收到 SIGINT / SIGTERM 后先关闭控制 API，再按相反顺序有序停机（插件并发停用并清理进程树）。
// tui 经 cli.Env.RunTUI 注入 kernel/tui.Run（M3.5a / M3.5b）：kernel/cli 不导入 kernel/tui，Bubble Tea 只被这个二进制入口引入。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/xiaoapple0/duohelm/internal/updatecli"
	"github.com/xiaoapple0/duohelm/internal/updatecli/builtin"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/cli"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
	"github.com/xiaoapple0/duohelm/kernel/tui"
)

// version 由 M4 打包阶段用 -ldflags -X 注入真实版本，此前固定为 dev。
var version = "dev"

// updateEnv 返回本二进制内置的更新环境（Component 与 CurrentVersion 由 kernel/cli 补全）。
func updateEnv() updatecli.Env { return builtin.For(version) }

// run 执行一次命令行调用；args 不含程序名。ctx 被取消表示收到停止请求（只有 daemon 会等待它）。
// 不认识的输入一律返回 usageError 且不向 stdout 写任何内容。
func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return cli.Execute(ctx, args, cli.Env{
		Stdout:    stdout,
		Stderr:    stderr,
		Version:   version,
		RunDaemon: runDaemonArgs,
		RunTUI:    tui.Run,
		// duohelm update 的内置更新源与信任公钥：发布构建按渠道（版本号带预发布标识为预发布渠道）经 -ldflags 注入，dev 构建与未注入渠道的构建为空，
		// 此时 --manifest-url 一律被拒绝（没有白名单项），只能用 --offline-dir 配合 --pubkey-file 更新；见 internal/updatecli/builtin。
		Update: updateEnv(),
		// resume 的交互确认读真实标准输入；run 的调用方（测试）不关心它，没有终端时 resume 必须 --yes。
		Stdin:      os.Stdin,
		IsTerminal: isTerminal,
		// plugin setup 在 duohelm 同目录查找随附的 uv。
		ExeDir: executableDir(),
	})
}

// runDaemonArgs 解析 daemon 之后的参数并运行 daemon，日志写 stderr。
func runDaemonArgs(ctx context.Context, args []string, stderr io.Writer) error {
	cfg, err := parseDaemonArgs(args)
	if err != nil {
		return err
	}
	return runDaemon(ctx, cfg, slog.New(slog.NewTextHandler(stderr, nil)))
}

func main() {
	ctx, stop := notifyShutdown(context.Background())
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "duohelm:", err)
		os.Exit(exitCode(err))
	}
}

// exitCode 在 [cli.ExitCode] 之上补充 daemon 专用的退出码：数据目录被占用是 [apistate.ExitDataDirLocked]。
// 映射放在这里而不是 kernel/cli：后者按 archtest R1 不能导入 kernel/internal/store。
func exitCode(err error) int {
	if errors.Is(err, store.ErrLocked) {
		return apistate.ExitDataDirLocked
	}
	return cli.ExitCode(err)
}

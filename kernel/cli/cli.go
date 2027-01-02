// Package cli 是 duohelm 的命令行：基于 cobra 的命令树，包括 daemon（常驻内核）、status 等客户端子命令与 tui 入口。
// 命令行客户端只是内核控制 API 的客户端（经 kernel/client），没有任何专属后门。
//
// # 边界
//
//   - 不得依赖 kernel/internal/...（archtest R1），与内核交互只走生成的契约 gen/go/... 与 kernel/client；
//   - 不导入 kernel/tui（避免 CLI 依赖 Bubble Tea、让 CLI 测试更轻），也不导入 daemon 的实现：
//     二者由 kernel/cmd/duohelm 经 [Env.RunTUI] 与 [Env.RunDaemon] 注入；未注入时对应命令返回运行期错误。
//
// # 命令与全局参数
//
//	duohelm --version
//	duohelm daemon <参数…>          参数原样交给 [Env.RunDaemon]（DisableFlagParsing），必须写在 daemon 之后
//	duohelm status                  内核版本、已运行时长、急停状态、插件按状态计数、任务数
//	duohelm plugin list             列出插件（NAME、PLUGIN ID、STATE、DISABLED、REASON）
//	duohelm plugin start|stop|pause <插件名>
//	duohelm plugin setup <插件目录名>|--all --plugins-dir <目录> [--uv-bin 路径] [--wheel-dir 目录] [--python-dir 目录] [--offline]
//	                                直接调用 uv 为插件在 <数据目录>/venvs 准备独立 Python 环境（幂等；不连接内核、不写审计，环境目录与 daemon --auto-setup-venv 一致）；
//	                                某个插件失败不影响其余，有失败退出码 1；--json 先输出完整 {ok, data_dir, uv, offline, plugins[]} 再退出
//	duohelm task list               列出调度任务
//	duohelm task runs <任务ID> [--limit N]
//	duohelm audit tail [--limit N]  最新的审计记录，按 seq 升序（最新在最后）
//	duohelm audit verify            校验审计链；不通过时退出码 1 并输出首个出错的 seq 与原因
//	duohelm halt [--reason 文本]    全局急停，立即执行不需要确认
//	duohelm resume [--reason 文本] [--yes]
//	                                解除急停；没有 --yes 时标准输入是终端才提示并要求输入 resume，不是终端以用法错误（退出码 2）拒绝
//	duohelm shutdown [--reason 文本] [--wait 30s]
//	                                请求本机内核有序停机（先写 kernel.shutdown 审计，与 SIGTERM 同一停机路径）；默认等待 api.json 消失且端口关闭，--wait 0 只确认已受理；--json 输出 {accepted, already_in_progress, stopped}
//	duohelm update check [--manifest-url URL|--offline-dir 目录] [--pubkey-file 文件]
//	                                验签更新清单并报告有没有可用更新（只读）；已是最新退出码 0；--json 输出 {current_version, latest_version, update_available, channel, artifact…}
//	duohelm update apply [同 check 的参数] [--yes]
//	                                下载校验并应用更新；没有 --yes 时标准输入是终端才提示并要求输入 update，不是终端以用法错误（退出码 2）拒绝；
//	                                本机内核运行中时先经控制 API 请求有序停机（带目标版本与制品摘要，由内核写 kernel.shutdown 审计），替换后需自行重启 daemon
//	duohelm events [--topic 前缀]...  持续打印内核事件直到 Ctrl+C（退出码 0）；断连或 90 秒无任何消息退出码 1；--json 为 JSON Lines
//	duohelm gateway list            列出已配对的跨机网关（ID、NAME、ADDR、STATE、ENABLED、PAIRED AT）
//	duohelm gateway pair --name <名> --addr <host:port> --code <配对码> [--fingerprint <指纹>]
//	                                用一次性配对码与网关配对；非私网地址在 stderr 提示改用 WireGuard / Tailscale；配对码不进任何输出与错误
//	duohelm gateway unpair <网关ID>  解除内核侧的配对（网关主机另需 duohelm-gateway unpair）
//	duohelm watchlist list          列出自选名单与“当前数量/上限”
//	duohelm watchlist add|remove <代码>...
//	                                添加 / 删除自选证券（代码如 600000.SH、510300.SH）；整个请求全部成功或全部不生效
//	duohelm remote enable [--addr host:port] [--tls-cert 文件 --tls-key 文件] [--allowed-host 主机]...
//	                                启用远程网页管理并热生效（默认监听 127.0.0.1:8443）；非回环地址在 stderr 打印安全风险提示
//	duohelm remote disable | status [--ca]   关闭 / 查看远程网页管理（--ca 只输出自签 CA 公钥证书 PEM）
//	duohelm remote pair --role readonly|ops|admin --name <设备名> [--ttl 5m]
//	                                生成一次性配对链接（凭证，只写 stdout）
//	duohelm remote devices list [--all] | revoke <device-id>
//	duohelm remote confirm-code [--ttl 2m]  生成高危操作的本机一次性确认码（凭证，只写 stdout）
//	duohelm tui                     交给 [Env.RunTUI]
//
// 全局参数 --data-dir（客户端命令定位状态文件，默认与 daemon 相同）与 --json（结构化输出）适用于客户端命令。
// 在 daemon 之前写全局参数（duohelm --data-dir x daemon）是用法错误，不静默丢弃也不转发。
//
// # 退出码（所有子命令统一，见 [ExitCode]）
//
//	0 成功；1 运行期错误；2 用法错误（含 cobra 自身的参数解析错误）；3 无法连接内核（未运行、状态文件非法、鉴权失败）。
//
// # 输出
//
// 默认输出面向人阅读，不保证稳定；--json 输出 protojson（UseProtoNames、EmitUnpopulated）一个 JSON 文档，
// 失败时 stdout 不输出任何内容、错误写在 stderr（例外有两处：audit verify 校验不通过、plugin setup 有插件失败：它们先把完整的结果写到 stdout，再以退出码 1 退出）。
// 服务端给出的文本（原因、payload）里的控制字符在人类输出中转义，不会控制用户的终端。Token 不会出现在任何输出里。
// 客户端类型固定为 cli（写入内核的操作审计）。
//
// # 已知限制
//
// 取当前时间只经注入的 [client.Clock]；默认输出的时间戳使用本机时区。
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"

	"github.com/spf13/cobra"

	"github.com/xiaoapple0/duohelm/internal/updatecli"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// Env 是命令行的运行环境。零值的 Stdout / Stderr 不可用，调用方必须给出。
type Env struct {
	Stdout, Stderr io.Writer
	// Version 是 duohelm --version 输出的版本串。
	Version string
	// Clock 是取当前时间的来源（计算已运行时长）；nil 为 [client.SystemClock]。
	Clock client.Clock

	// RunDaemon 运行 daemon 子命令；args 是 daemon 之后的原始参数（未经 cobra 解析），stderr 供它写日志。
	// 它返回的 *UsageError 映射为退出码 2，其他错误为 1。nil 表示未接入：daemon 命令返回运行期错误。
	// Stdin 是标准输入，resume 与 update apply 的交互确认读它；nil 视为非终端（Fail-Closed）。
	Stdin io.Reader
	// IsTerminal 判断 Stdin 是否是交互终端（resume 与 update apply 在没有 --yes 时据此决定提示确认还是以用法错误拒绝）；
	// 可注入以便测试三种确认路径，nil 视为非终端（Fail-Closed，即必须 --yes）。
	IsTerminal func(io.Reader) bool

	// ExeDir 是 duohelm 可执行文件所在目录，plugin setup 在其中查找随附的 uv；空表示不查随附（只看 --uv-bin 与 PATH）。
	ExeDir string

	// Update 是 update 命令的装配：内置更新源与信任公钥、默认清单地址，以及测试里可注入的渠道判定与外部命令。
	// Component 与 CurrentVersion 由命令按 Version 补全，不必设置。零值没有内置更新源与公钥：
	// --manifest-url 一律被拒绝，--pubkey-file 必须给出（见 internal/updatecli）。
	Update updatecli.Env

	RunDaemon func(ctx context.Context, args []string, stderr io.Writer) error
	// RunTUI 运行 tui 子命令；nil 表示未接入：tui 命令返回运行期错误。
	RunTUI func(ctx context.Context, opts client.Options) error
}

// UsageError 表示命令行用法错误（退出码 2），区别于运行期失败。
type UsageError struct{ msg string }

func (e *UsageError) Error() string { return e.msg }

// Usagef 构造一个 [*UsageError]。
func Usagef(format string, a ...any) error { return &UsageError{msg: fmt.Sprintf(format, a...)} }

// ExitCode 把 Execute 返回的错误映射为进程退出码：nil 为 0；用法错误为 2；无法连接内核
// （[client.ErrNotRunning]、[client.ErrStateInvalid]、[client.ErrUnauthenticated]）为 3；其余为 1。
func ExitCode(err error) int {
	var u *UsageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &u):
		return 2
	case errors.Is(err, client.ErrNotRunning), errors.Is(err, client.ErrStateInvalid), errors.Is(err, client.ErrUnauthenticated):
		return 3
	}
	return 1
}

// globals 是全局参数。
type globals struct {
	dataDir string
	json    bool
}

// Execute 解析并执行一次命令行调用；args 不含程序名。ctx 被取消表示收到停止请求（只有 daemon 等长期命令会等待它）。
// 错误由调用方统一打印（cobra 的错误与用法输出已关闭），退出码用 [ExitCode]。
// 不认识的输入一律返回 [*UsageError] 且不向 stdout 写任何内容。
func Execute(ctx context.Context, args []string, env Env) error {
	if env.Clock == nil {
		env.Clock = client.SystemClock
	}
	var (
		g   globals
		ran atomic.Bool // 命令的运行函数开始执行：在此之前的错误都是参数解析错误
	)
	root := newRootCmd(&g, &env, args)
	root.PersistentPreRun = func(*cobra.Command, []string) { ran.Store(true) }
	if args == nil {
		// cobra 的 SetArgs(nil) 等于没设置，ExecuteC 会改读宿主进程的 os.Args[1:]；无参数必须是真正的空参数。
		args = []string{}
	}
	root.SetArgs(args)
	root.SetOut(env.Stdout)
	root.SetErr(env.Stderr)
	err := root.ExecuteContext(ctx)
	var u *UsageError
	if err != nil && !ran.Load() && !errors.As(err, &u) {
		// cobra 自身的参数解析错误（未知参数、未知子命令、缺参数、参数个数不对）统一是用法错误。
		return Usagef("%v（用 duohelm --help 查看用法）", err)
	}
	return err
}

func newRootCmd(g *globals, env *Env, rawArgs []string) *cobra.Command {
	var version bool
	root := &cobra.Command{
		Use:           "duohelm",
		Short:         "DuoHelm 内核、命令行与终端界面",
		SilenceErrors: true,
		SilenceUsage:  true,
		// 没有运行函数的根命令会在无参数时打印帮助并成功退出；这里要求必须给出子命令。
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !version {
				return Usagef("缺少子命令（用 duohelm --help 查看用法）")
			}
			_, err := fmt.Fprintf(env.Stdout, "duohelm %s\n", env.Version)
			return err
		},
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return Usagef("%v（用 duohelm --help 查看用法）", err) })
	root.Flags().BoolVar(&version, "version", false, "显示版本并退出")
	root.PersistentFlags().StringVar(&g.dataDir, "data-dir", "", "数据目录，客户端命令据此找到内核状态文件（默认 <用户配置目录>/duohelm，与 daemon 相同）")
	root.PersistentFlags().BoolVar(&g.json, "json", false, "输出 JSON（protojson，一条命令一个文档）")
	root.AddCommand(newDaemonCmd(env, rawArgs), newStatusCmd(g, env), newPluginCmd(g, env), newTaskCmd(g, env), newAuditCmd(g, env),
		newHaltCmd(g, env), newResumeCmd(g, env), newShutdownCmd(g, env), newUpdateCmd(g, env), newEventsCmd(g, env), newGatewayCmd(g, env), newWatchlistCmd(g, env), newRemoteCmd(g, env), newTUICmd(g, env))
	return root
}

// newDaemonCmd 的参数解析保持原有实现：DisableFlagParsing 让 cobra 不碰 daemon 之后的任何参数，原样交给 RunDaemon。
func newDaemonCmd(env *Env, rawArgs []string) *cobra.Command {
	return &cobra.Command{
		Use:                "daemon [参数…]",
		Short:              "运行常驻内核（参数见 duohelm daemon 的用法错误提示）",
		DisableFlagParsing: true,
		SilenceErrors:      true,
		SilenceUsage:       true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// cobra 会跳过 daemon 之前的全局参数继续找到它；daemon 的参数必须在 daemon 之后，前置的不静默丢弃也不转发。
			if len(rawArgs) == 0 || rawArgs[0] != "daemon" {
				return Usagef("全局参数不能写在 daemon 之前：请把参数写在 daemon 之后，例如 duohelm daemon --plugins-dir <目录> --data-dir <目录>")
			}
			if env.RunDaemon == nil {
				return errors.New("daemon 未接入这个构建")
			}
			return env.RunDaemon(cmd.Context(), args, env.Stderr)
		},
	}
}

func newTUICmd(g *globals, env *Env) *cobra.Command {
	return &cobra.Command{
		Use:   "tui",
		Short: "打开终端界面",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if env.RunTUI == nil {
				return errors.New("终端界面未接入这个构建")
			}
			if err := g.checkDataDir(cmd); err != nil {
				return err
			}
			return env.RunTUI(cmd.Context(), client.Options{DataDir: g.dataDir, ClientType: client.TypeTUI, Clock: env.Clock})
		},
	}
}

// checkDataDir 拒绝显式给出的空串或纯空白数据目录：它是笔误（例如脚本里的空变量）而不是“用默认值”，
// 与 daemon 对 --data-dir 的判定同一口径。只有完全没写 --data-dir 才回退到默认目录。
func (g *globals) checkDataDir(cmd *cobra.Command) error {
	if cmd.Flags().Changed("data-dir") && strings.TrimSpace(g.dataDir) == "" {
		return Usagef("--data-dir 不能为空白")
	}
	return nil
}

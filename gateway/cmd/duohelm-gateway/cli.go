package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/spf13/cobra"

	"github.com/xiaoapple0/duohelm/gateway/internal/server"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
	"github.com/xiaoapple0/duohelm/internal/updatecli"
)

// DefaultDataDirName 是网关默认数据目录在用户配置目录下的目录名；与内核的 duohelm 目录分开，网关与内核各管各的状态。
const defaultDataDirName = "duohelm-gateway"

// 退出码。
const (
	exitOK          = 0
	exitRuntime     = 1
	exitUsage       = 2
	exitUnreachable = 3
)

// Backend 是 serve 使用的转发后端，并要求在停机时可关闭。
type Backend interface {
	server.Backend
	Close()
}

// Env 是命令行的运行环境。Stdout / Stderr 必填；其余为零值时取生产默认。
type Env struct {
	Stdout, Stderr io.Writer
	// Version 是 --version 输出的版本串。
	Version string
	// Clock 是 serve 使用的时钟（配对码过期、心跳超时、证书有效期）；nil 为系统时间。
	Clock gwcrypto.Clock
	// DefaultDataDir 返回省略 --data-dir 时的数据目录；nil 为 <用户配置目录>/duohelm-gateway。
	DefaultDataDir func() (string, error)
	// NewBackend 按 --plugin-dir 创建转发后端；nil 为 [defaultBackend]（省略 --plugin-dir 用进程内回声后端，指定时真实托管插件子进程）。
	NewBackend func(pluginDir string) (Backend, error)

	// Update 是 update 命令的装配：内置更新源与信任公钥、默认清单地址，以及测试里可注入的渠道判定与外部命令。
	// Component 与 CurrentVersion 由命令按 Version 补全，不必设置。零值没有内置更新源与公钥：
	// --manifest-url 一律被拒绝，--pubkey-file 必须给出（见 internal/updatecli）。
	Update updatecli.Env
	// Stdin 与 IsTerminal 只有 update apply 的交互确认使用：没有 --yes 时标准输入是终端才提示并要求输入 update，
	// 不是终端（或任一为 nil，Fail-Closed）以用法错误拒绝。
	Stdin      io.Reader
	IsTerminal func(io.Reader) bool
}

// usageError 表示命令行用法错误（退出码 2），区别于运行期失败。
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return &usageError{msg: fmt.Sprintf(format, a...)} }

// exitCode 把 [execute] 返回的错误映射为进程退出码：nil 为 0；用法错误为 2；无法连接本机网关为 3；其余为 1。
func exitCode(err error) int {
	var (
		u *usageError
		c *unreachableError
	)
	switch {
	case err == nil:
		return exitOK
	case errors.As(err, &u):
		return exitUsage
	case errors.As(err, &c):
		return exitUnreachable
	}
	return exitRuntime
}

// run 是测试入口：与 [execute] 相同，但把退出码一并算出。
func run(ctx context.Context, args []string, env Env) (int, error) {
	err := execute(ctx, args, env)
	return exitCode(err), err
}

// execute 解析并执行一次命令行调用；args 不含程序名。ctx 被取消表示收到停止请求（只有 serve 会等待它）。
// 错误由调用方统一打印（cobra 的错误与用法输出已关闭）。不认识的输入一律返回 [*usageError] 且不向 stdout 写任何内容。
func execute(ctx context.Context, args []string, env Env) error {
	var ran atomic.Bool // 命令的运行函数开始执行：在此之前的错误都是参数解析错误
	g := &globals{}
	root := newRootCmd(g, &env)
	root.PersistentPreRun = func(*cobra.Command, []string) { ran.Store(true) }
	if args == nil {
		// cobra 的 SetArgs(nil) 等于没设置，会改读宿主进程的 os.Args[1:]；无参数必须是真正的空参数。
		args = []string{}
	}
	root.SetArgs(args)
	root.SetOut(env.Stdout)
	root.SetErr(env.Stderr)
	err := root.ExecuteContext(ctx)
	var u *usageError
	if err != nil && !ran.Load() && !errors.As(err, &u) {
		// cobra 自身的参数解析错误（未知参数、未知子命令、缺参数、参数个数不对）统一是用法错误。
		return usagef("%v（用 duohelm-gateway --help 查看用法）", err)
	}
	return err
}

// globals 是全局参数。
type globals struct{ dataDir string }

func newRootCmd(g *globals, env *Env) *cobra.Command {
	var showVersion bool
	root := &cobra.Command{
		Use:           "duohelm-gateway",
		Short:         "DuoHelm 独立网关宿主",
		SilenceErrors: true,
		SilenceUsage:  true,
		// 没有运行函数的根命令会在无参数时打印帮助并成功退出；这里要求必须给出子命令。
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !showVersion {
				return usagef("缺少子命令（用 duohelm-gateway --help 查看用法）")
			}
			_, err := fmt.Fprintf(env.Stdout, "duohelm-gateway %s\n", env.Version)
			return err
		},
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return usagef("%v（用 duohelm-gateway --help 查看用法）", err)
	})
	root.Flags().BoolVar(&showVersion, "version", false, "显示版本并退出")
	root.PersistentFlags().StringVar(&g.dataDir, "data-dir", "", "网关私有数据目录（默认 <用户配置目录>/duohelm-gateway）；管理命令据此找到 gateway-api.json")
	root.AddCommand(newServeCmd(g, env), newPairCmd(g, env), newUnpairCmd(g, env), newStatusCmd(g, env),
		newGuardCmd(g, env), newExecutionCmd(g, env, true), newExecutionCmd(g, env, false), newUpdateCmd(g, env))
	return root
}

// resolveDataDir 返回绝对数据目录。显式给出的空串或纯空白是笔误（例如脚本里的空变量）而不是“用默认值”，
// 一律是用法错误；serve 与全部管理命令共用这一个判定。相对路径按当前目录转成绝对路径（state.Open 只接受绝对路径）。
func (g *globals) resolveDataDir(cmd *cobra.Command, env *Env) (string, error) {
	dir := g.dataDir
	if cmd.Flags().Changed("data-dir") {
		if strings.TrimSpace(dir) == "" {
			return "", usagef("--data-dir 不能为空白")
		}
	} else {
		var err error
		if dir, err = env.defaultDataDir(); err != nil {
			return "", err
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("解析数据目录 %q: %w", dir, err)
	}
	return abs, nil
}

func (e *Env) defaultDataDir() (string, error) {
	if e.DefaultDataDir != nil {
		return e.DefaultDataDir()
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("无法确定默认数据目录（%w），请用 --data-dir 指定", err)
	}
	return filepath.Join(base, defaultDataDirName), nil
}

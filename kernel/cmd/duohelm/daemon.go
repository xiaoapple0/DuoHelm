package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// daemonUsage 是 daemon 子命令的用法，出现在参数错误里。
const daemonUsage = "用法: duohelm daemon --plugins-dir <目录> [--runtime-dir <目录>]"

// daemonConfig 是 daemon 子命令的配置。除两个命令行参数外的字段只供测试注入，命令行无法设置。
type daemonConfig struct {
	// PluginsDir 是插件根目录：它的每个直接子目录（名字不以 "." 开头）若含 duohelm.toml，就是一个插件。
	PluginsDir string
	// RuntimeDir 是会话私有目录（就绪文件、socket）的父目录，空表示系统临时目录。
	RuntimeDir string

	// tune 在创建每个 Supervisor 之前调整它的选项（测试用来放宽冷启动的握手时限）；nil 表示不调整。
	tune func(*supervisor.Options)
	// ready 在全部插件已发起启用（StartAll 返回）之后调用一次，交出 Manager；回调必须立即返回。
	ready func(*supervisor.Manager)
}

// parseDaemonArgs 解析 daemon 子命令的参数（args 不含 "daemon" 本身）。
// 参数不合法一律返回 usageError，且不向任何输出流写内容：错误由调用方统一打印。
func parseDaemonArgs(args []string) (daemonConfig, error) {
	var cfg daemonConfig
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfg.PluginsDir, "plugins-dir", "", "插件根目录（必填）")
	fs.StringVar(&cfg.RuntimeDir, "runtime-dir", "", "会话私有目录的父目录（可选，默认系统临时目录）")
	if err := fs.Parse(args); err != nil {
		return daemonConfig{}, usagef("daemon 参数错误: %v\n%s", err, daemonUsage)
	}
	if fs.NArg() != 0 {
		return daemonConfig{}, usagef("daemon 不接受多余的位置参数 %q\n%s", fs.Args(), daemonUsage)
	}
	if strings.TrimSpace(cfg.PluginsDir) == "" {
		return daemonConfig{}, usagef("daemon 必须指定 --plugins-dir\n%s", daemonUsage)
	}
	// 显式给了空白的 --runtime-dir 是笔误而不是“用默认值”：不静默放过。
	runtimeSet := false
	fs.Visit(func(f *flag.Flag) { runtimeSet = runtimeSet || f.Name == "runtime-dir" })
	if runtimeSet && strings.TrimSpace(cfg.RuntimeDir) == "" {
		return daemonConfig{}, usagef("--runtime-dir 不能为空白\n%s", daemonUsage)
	}
	return cfg, nil
}

// resolveDir 把目录参数转成绝对路径并确认它是一个目录。必须是绝对路径：插件以 cmd.Dir = 插件目录 拉起，
// 相对路径会被再按 cmd.Dir 解析一次而指向错误的位置。
func resolveDir(flagName, dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("--%s %q: %w", flagName, dir, err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("--%s %q: %w", flagName, dir, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("--%s %q 不是目录", flagName, dir)
	}
	return abs, nil
}

// discoverPlugins 返回 pluginsDir 下的插件目录（绝对路径，按名字排序）。
//
//   - 只看直接子目录（符号链接按它指向的目标判断）；名字以 "." 开头的（.git、.venv 之类）跳过。
//   - 没有 duohelm.toml 的子目录不是插件，记一条警告后跳过；duohelm.toml 的状态读取失败（权限等）是错误，不当作“没有”。
//     存在即算数（含符号链接与悬空链接）：它是否合法由 manifest.Load 判断。
//   - 清单本身是否合法不在这里判断：损坏的清单让该插件在 Start 时进入 failed，不影响其他插件。
//   - 两个目录里的清单声明同一个插件 ID 是错误：后续状态、配置与密钥都按 ID 区分，二义性必须在启动前拒绝。
func discoverPlugins(pluginsDir string, logger *slog.Logger) ([]string, error) {
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		return nil, fmt.Errorf("读取插件目录: %w", err)
	}
	var dirs []string
	owner := map[string]string{} // 插件 ID → 目录名
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		dir := filepath.Join(pluginsDir, name)
		fi, err := os.Stat(dir)
		if err != nil {
			return nil, fmt.Errorf("读取插件目录项 %q: %w", name, err)
		}
		if !fi.IsDir() {
			continue
		}
		// 用 Lstat 而非 Stat：manifest.Load 拒绝符号链接清单，悬空的链接也必须交给它判 failed，而不是当作“没有清单”跳过。
		if _, err := os.Lstat(filepath.Join(dir, manifest.FileName)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				logger.Warn("子目录没有清单文件，不是插件，已忽略", "dir", name, "manifest", manifest.FileName)
				continue
			}
			return nil, fmt.Errorf("读取插件 %q 的清单状态: %w", name, err)
		}
		if m, err := manifest.Load(dir); err == nil {
			if prev, dup := owner[m.Plugin.ID]; dup {
				return nil, fmt.Errorf("插件 ID %q 同时由目录 %q 与 %q 声明", m.Plugin.ID, prev, name)
			}
			owner[m.Plugin.ID] = name
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

// runDaemon 启用 PluginsDir 下的全部插件并一直运行，直到 ctx 被取消，然后并发有序地停用全部插件
// （Shutdown RPC → 超时后强杀整棵进程树 → 清理会话目录）并返回。
//
// 进程树管理只经 supervisor：本包不直接依赖 proctree。单个插件启动失败（清单损坏、缺 .venv、不兼容……）
// 只记日志、不影响其他插件，也不让 daemon 退出。M1 的 daemon 不负责创建插件的 .venv：缺环境的插件直接进入 failed，
// 依赖安装（uv sync）留待后续里程碑。停用中任何一个插件清理失败，返回的错误里会包含它。
func runDaemon(ctx context.Context, cfg daemonConfig, logger *slog.Logger) error {
	pluginsDir, err := resolveDir("plugins-dir", cfg.PluginsDir)
	if err != nil {
		return err
	}
	runtimeDir := ""
	if cfg.RuntimeDir != "" {
		if runtimeDir, err = resolveDir("runtime-dir", cfg.RuntimeDir); err != nil {
			return err
		}
	}
	dirs, err := discoverPlugins(pluginsDir, logger)
	if err != nil {
		return err
	}

	mgr := supervisor.NewManager()
	for _, dir := range dirs {
		opts := supervisor.Options{PluginDir: dir, RuntimeDir: runtimeDir, Logger: logger, KernelVersion: version}
		if cfg.tune != nil {
			cfg.tune(&opts)
		}
		s, err := supervisor.New(opts)
		if err != nil {
			return fmt.Errorf("创建插件 %q 的 Supervisor: %w", filepath.Base(dir), err)
		}
		// 以目录名登记：它在目录内必然唯一，且清单损坏（读不出 ID）的插件也有稳定的名字。
		if err := mgr.Add(filepath.Base(dir), s); err != nil {
			return err
		}
	}
	if len(dirs) == 0 {
		logger.Warn("插件目录下没有任何插件，daemon 将空转直到收到停止信号", "plugins_dir", pluginsDir)
	}

	if err := mgr.StartAll(); err != nil {
		logger.Error("部分插件未能启用，其余插件不受影响", "error", err)
	}
	logger.Info("daemon 已启动", "plugins_dir", pluginsDir, "plugins", len(dirs))
	if cfg.ready != nil {
		cfg.ready(mgr)
	}

	<-ctx.Done()
	logger.Info("收到停止信号，正在停用全部插件", "reason", context.Cause(ctx))
	if err := mgr.StopAll(); err != nil {
		return fmt.Errorf("停用插件: %w", err)
	}
	logger.Info("daemon 已停止，全部插件已停用")
	return nil
}

// shutdownSignals 是触发有序停机的信号。Windows 上 os.Interrupt 对应 Ctrl+C / Ctrl+Break，
// SIGTERM 对应控制台关闭、注销与关机事件（Go 运行时的映射）。
var shutdownSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

// notifyShutdown 返回在收到 shutdownSignals 之一时被取消的上下文。stop 注销信号处理，调用方在 run 返回后调用。
// 信号处理在 run 返回前一直保持注册：停机过程中再来的信号只是重复取消，不会打断有序停用；
// 停用的总耗时由各插件的 Shutdown 超时与进程树强杀兜底，是有界的。
func notifyShutdown(parent context.Context) (ctx context.Context, stop context.CancelFunc) {
	return signal.NotifyContext(parent, shutdownSignals...)
}

// usageError 表示命令行用法错误（退出码 2），区别于运行期失败（退出码 1）。
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return &usageError{msg: fmt.Sprintf(format, a...)} }

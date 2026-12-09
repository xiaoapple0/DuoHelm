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
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// daemonUsage 是 daemon 子命令的用法，出现在参数错误里。
const daemonUsage = "用法: duohelm daemon --plugins-dir <目录> [--runtime-dir <目录>] [--data-dir <目录>] [--secrets-backend none|keyring|file] [--secrets-passphrase-file <路径>]"

// 密钥库后端的命令行取值。none 表示不打开密钥库（M2 没有任何消费者，默认不触碰系统密钥库）。
const (
	secretsBackendNone    = "none"
	secretsBackendKeyring = string(secrets.BackendKeyring)
	secretsBackendFile    = string(secrets.BackendFile)
)

// shutdownTimeout 是停机阶段写 kernel.stop、停调度器这类收尾动作的总上限。停机时 daemon 的 ctx 已被取消，
// 收尾动作必须用脱离取消的上下文，但不能无限等待。
// 预算在插件停用与 plugin.state 队列排空之后才开始计时，所以慢停的插件不会耗尽它。
const shutdownTimeout = 30 * time.Second

// daemonConfig 是 daemon 子命令的配置。除命令行参数外的字段只供测试注入，命令行无法设置。
type daemonConfig struct {
	// PluginsDir 是插件根目录：它的每个直接子目录（名字不以 "." 开头）若含 duohelm.toml，就是一个插件。
	PluginsDir string
	// RuntimeDir 是会话私有目录（就绪文件、socket）的父目录，空表示系统临时目录。
	RuntimeDir string
	// DataDir 是数据目录（SQLite 数据库、单实例锁、密钥文件），空表示 <os.UserConfigDir()>/duohelm。
	DataDir string
	// SecretsBackend 是 none / keyring / file，空等同 none。
	SecretsBackend string
	// SecretsPassphraseFile 是口令文件路径：SecretsBackend 为 file 时必填，其他后端不得给出。
	SecretsPassphraseFile string

	// tune 在创建每个 Supervisor 之前调整它的选项（测试用来放宽冷启动的握手时限）；nil 表示不调整。
	// 它在 daemon 装配好 OnStateChange 之后调用，测试若覆盖 OnStateChange 就会让审计与事件失效，由测试自己负责。
	tune func(*supervisor.Options)
	// ready 在全部插件已发起启用（StartAll 返回）之后调用一次，交出 Manager；回调必须立即返回。
	ready func(*supervisor.Manager)
	// openSecrets 替换 secrets.Open（测试用它避开真实系统密钥库）；nil 表示 secrets.Open。
	openSecrets func(context.Context, secrets.Options) (secrets.Store, error)
	// shutdownTimeout 覆盖 shutdownTimeout 常量（测试用，把 30 秒缩短）；0 表示用常量。
	shutdownTimeout time.Duration
	// beforeStopPlugins 在停机时、停用插件之前调用（测试用它模拟“停用插件很慢”）；nil 表示不调用。
	beforeStopPlugins func()
}

// validateSecretsFlags 校验密钥库后端与口令文件的组合：未知后端、file 缺口令文件、其他后端多给口令文件都是用法错误，
// 不静默忽略（给了口令文件却没有用上，会让人误以为密钥文件受它保护）。
func validateSecretsFlags(backend, passphraseFile string, passphraseSet bool) error {
	switch backend {
	case secretsBackendNone, secretsBackendKeyring:
		if passphraseSet || passphraseFile != "" {
			return usagef("--secrets-passphrase-file 只在 --secrets-backend file 时使用（当前后端 %q）\n%s", backend, daemonUsage)
		}
	case secretsBackendFile:
		if strings.TrimSpace(passphraseFile) == "" {
			return usagef("--secrets-backend file 必须同时指定非空白的 --secrets-passphrase-file\n%s", daemonUsage)
		}
	default:
		return usagef("--secrets-backend 只能是 none、keyring 或 file，实际 %q\n%s", backend, daemonUsage)
	}
	return nil
}

// parseDaemonArgs 解析 daemon 子命令的参数（args 不含 "daemon" 本身）。
// 参数不合法一律返回 usageError，且不向任何输出流写内容：错误由调用方统一打印。
func parseDaemonArgs(args []string) (daemonConfig, error) {
	var cfg daemonConfig
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfg.PluginsDir, "plugins-dir", "", "插件根目录（必填）")
	fs.StringVar(&cfg.RuntimeDir, "runtime-dir", "", "会话私有目录的父目录（可选，默认系统临时目录）")
	fs.StringVar(&cfg.DataDir, "data-dir", "", "数据目录（可选，默认 <用户配置目录>/duohelm）")
	fs.StringVar(&cfg.SecretsBackend, "secrets-backend", secretsBackendNone, "密钥库后端 none|keyring|file（默认 none）")
	fs.StringVar(&cfg.SecretsPassphraseFile, "secrets-passphrase-file", "", "口令文件路径（--secrets-backend file 时必填）")
	if err := fs.Parse(args); err != nil {
		return daemonConfig{}, usagef("daemon 参数错误: %v\n%s", err, daemonUsage)
	}
	if fs.NArg() != 0 {
		return daemonConfig{}, usagef("daemon 不接受多余的位置参数 %q\n%s", fs.Args(), daemonUsage)
	}
	if strings.TrimSpace(cfg.PluginsDir) == "" {
		return daemonConfig{}, usagef("daemon 必须指定 --plugins-dir\n%s", daemonUsage)
	}
	// 显式给了空白的目录参数是笔误而不是“用默认值”：不静默放过。
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["runtime-dir"] && strings.TrimSpace(cfg.RuntimeDir) == "" {
		return daemonConfig{}, usagef("--runtime-dir 不能为空白\n%s", daemonUsage)
	}
	if set["data-dir"] && strings.TrimSpace(cfg.DataDir) == "" {
		return daemonConfig{}, usagef("--data-dir 不能为空白\n%s", daemonUsage)
	}
	if err := validateSecretsFlags(cfg.SecretsBackend, cfg.SecretsPassphraseFile, set["secrets-passphrase-file"]); err != nil {
		return daemonConfig{}, err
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

// resolveDataDir 返回数据目录的绝对路径：显式给出的按原样取绝对路径，省略时用 <os.UserConfigDir()>/duohelm
// （Windows 为 %AppData%\duohelm，macOS 为 ~/Library/Application Support/duohelm，Linux 为 $XDG_CONFIG_HOME/duohelm
// 或 ~/.config/duohelm）。目录本身的创建与权限校验由 store.Open 负责，这里不要求它已存在。
// 取不到用户配置目录（HOME 等环境变量缺失）是运行期错误：不退化到当前目录或临时目录。
func resolveDataDir(dir string) (string, error) {
	// 空串表示“用默认值”；纯空白不是（命令行层已拒绝，这里对直接构造 daemonConfig 的调用方再把一道关）。
	if dir != "" && strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("数据目录不能为空白")
	}
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("无法确定默认数据目录（%w），请用 --data-dir 指定", err)
		}
		dir = filepath.Join(base, "duohelm")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("--data-dir %q: %w", dir, err)
	}
	return abs, nil
}

// schemaVersion 返回数据库已应用的最高迁移版本。读取失败是错误，绝不当作 0。
func schemaVersion(ctx context.Context, st *store.Store) (int64, error) {
	var v int64
	if err := st.DB().QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, fmt.Errorf("读取 schema 版本: %w", err)
	}
	return v, nil
}

// calendarFor 返回覆盖 now 所在年份与次年的模拟日历（按交易所时区取年份）。它只是平台阶段的骨架，不含节假日。
func calendarFor(now time.Time) (scheduler.WeekdayCalendar, error) {
	loc, err := scheduler.Location()
	if err != nil {
		return scheduler.WeekdayCalendar{}, err
	}
	year := now.In(loc).Year()
	return scheduler.NewWeekdayCalendar(
		civil.Date{Year: year, Month: time.January, Day: 1},
		civil.Date{Year: year + 1, Month: time.December, Day: 31},
	)
}

// openSecretsFor 按参数打开密钥库；none 时不打开任何东西，返回 (nil, nil)。后端名由调用方（cfg.SecretsBackend）写入 kernel.start 审计与日志。
func openSecretsFor(ctx context.Context, cfg daemonConfig, dataDir string) (secrets.Store, error) {
	if cfg.SecretsBackend == secretsBackendNone {
		return nil, nil
	}
	opts := secrets.Options{Backend: secrets.Backend(cfg.SecretsBackend), DataDir: dataDir}
	if cfg.SecretsBackend == secretsBackendFile {
		abs, err := filepath.Abs(cfg.SecretsPassphraseFile)
		if err != nil {
			return nil, fmt.Errorf("--secrets-passphrase-file %q: %w", cfg.SecretsPassphraseFile, err)
		}
		opts.PassphraseFile = abs
	}
	open := cfg.openSecrets
	if open == nil {
		open = secrets.Open
	}
	return open(ctx, opts)
}

// runDaemon 按固定顺序装配并运行内核，直到 ctx 被取消，然后按相反顺序有序停机。任一启动步骤失败都会释放已获取的资源并返回错误。
//
// 启动：
//  1. store.Open（数据目录、单实例锁、迁移）；
//  2. audit.Verify：链校验失败即拒绝启动（Fail-Closed），错误里带第一个出错的 seq；
//  3. 按 --secrets-backend 打开密钥库（none 跳过）：口令错误、文件损坏、系统密钥库不可用都在这里失败，此时还没有写 kernel.start；
//  4. 写审计 kernel.start（version、schema_version、keyring_backend）；
//  5. 创建事件总线，启动调度器（WeekdayCalendar 覆盖当年与次年、默认 Gate、不注册任何任务）；
//  6. 启动插件托管，每个 Supervisor 的 OnStateChange 经 statePump 写 plugin.state 审计并发布 plugin.state 事件。
//
// 停机：停用插件 → 排空 plugin.state 队列 → scheduler.Stop → 关闭事件总线 → 写审计 kernel.stop → 关闭密钥库 → 关闭 store（释放锁）。
// 某一步失败不跳过后面的步骤，错误合并后返回；kernel.stop 只在 kernel.start 已写入时写（启动在第 4 步之后失败也会写）。
//
// 无法再静默的目录参数错误（插件目录、runtime 目录、重复插件 ID）在打开数据目录之前就返回，不留下任何副作用。
// 进程树管理只经 supervisor：本包不直接依赖 proctree。单个插件启动失败（清单损坏、缺 .venv、不兼容……）
// 只记日志、不影响其他插件，也不让 daemon 退出。daemon 不负责创建插件的 .venv：缺环境的插件直接进入 failed，
// 依赖安装（uv sync）留待后续里程碑。
func runDaemon(ctx context.Context, cfg daemonConfig, logger *slog.Logger) (err error) {
	if cfg.SecretsBackend == "" {
		cfg.SecretsBackend = secretsBackendNone
	}
	if err := validateSecretsFlags(cfg.SecretsBackend, cfg.SecretsPassphraseFile, cfg.SecretsPassphraseFile != ""); err != nil {
		return err
	}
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
	dataDir, err := resolveDataDir(cfg.DataDir)
	if err != nil {
		return err
	}

	// 1. store
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		return fmt.Errorf("打开数据目录 %q: %w", dataDir, err)
	}
	defer func() { _ = st.Close() }() // 失败路径兜底释放锁；正常路径在 teardown 里显式关闭并上报错误（Close 可重复调用）

	// 2. 审计链校验
	alog := audit.New(st, nil)
	vr, err := alog.Verify(ctx)
	if err != nil {
		return fmt.Errorf("审计链校验失败，拒绝启动: %w", err)
	}
	logger.Info("审计链校验通过", "records", vr.Records, "head_seq", vr.HeadSeq)

	// 3. 密钥库
	sec, err := openSecretsFor(ctx, cfg, dataDir)
	if err != nil {
		return fmt.Errorf("打开密钥库（后端 %s）: %w", cfg.SecretsBackend, err)
	}
	closeSecrets := func() error {
		if c, ok := sec.(io.Closer); ok {
			return c.Close()
		}
		return nil
	}
	defer func() { _ = closeSecrets() }() // 失败路径兜底；Close 幂等

	// 4. kernel.start
	schemaVer, err := schemaVersion(ctx, st)
	if err != nil {
		return err
	}
	if _, err := alog.Append(ctx, audit.Entry{Actor: kernelActor, Action: "kernel.start", Payload: map[string]any{
		"version":         version,
		"schema_version":  schemaVer,
		"keyring_backend": cfg.SecretsBackend,
	}}); err != nil {
		return fmt.Errorf("写入 kernel.start 审计: %w", err)
	}
	logger.Info("内核已启动", "version", version, "data_dir", dataDir, "schema_version", schemaVer, "keyring_backend", cfg.SecretsBackend)

	// 从这里起 kernel.start 已落库：任何返回路径都必须经 teardown 写 kernel.stop。
	var (
		bus  = eventbus.New(eventbus.Options{})
		pump = newStatePump(context.WithoutCancel(ctx), alog, bus, logger)
		eng  *scheduler.Engine
		mgr  = supervisor.NewManager()
	)
	teardown := func(reason string) error {
		var errs []error
		if cfg.beforeStopPlugins != nil {
			cfg.beforeStopPlugins()
		}
		if e := mgr.StopAll(); e != nil {
			errs = append(errs, fmt.Errorf("停用插件: %w", e))
		}
		pump.close() // 停用过程中产生的状态变化全部写完审计、发布之后，才停调度器与总线
		// 收尾预算在插件停用与队列排空之后才开始计时：单个插件的 Shutdown 时限就可达 30 秒，
		// 若在此之前计时，慢停的插件会让 scheduler.Stop 与 kernel.stop 因 DeadlineExceeded 失败。
		timeout := shutdownTimeout
		if cfg.shutdownTimeout > 0 {
			timeout = cfg.shutdownTimeout
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		if eng != nil {
			if e := eng.Stop(sctx); e != nil {
				errs = append(errs, fmt.Errorf("停止调度器: %w", e))
			}
		}
		bus.Close()
		if _, e := alog.Append(sctx, audit.Entry{Actor: kernelActor, Action: "kernel.stop", Payload: map[string]any{"reason": reason}}); e != nil {
			errs = append(errs, fmt.Errorf("写入 kernel.stop 审计: %w", e))
		}
		if e := closeSecrets(); e != nil {
			errs = append(errs, fmt.Errorf("关闭密钥库: %w", e))
		}
		if e := st.Close(); e != nil {
			errs = append(errs, fmt.Errorf("关闭数据库: %w", e))
		}
		return errors.Join(errs...)
	}
	fail := func(cause error) error {
		if e := teardown("startup_failed"); e != nil {
			return errors.Join(cause, e)
		}
		return cause
	}

	// 5. 事件总线（上面已创建）与调度器
	cal, err := calendarFor(time.Now())
	if err != nil {
		return fail(fmt.Errorf("构造调度日历: %w", err))
	}
	eng, err = scheduler.NewEngine(scheduler.Options{
		Store:    scheduler.NewStore(st, alog, nil),
		Registry: scheduler.NewRegistry(),
		Calendar: cal,
		Bus:      bus,
		Logger:   logger,
	})
	if err != nil {
		return fail(fmt.Errorf("创建调度器: %w", err))
	}
	if err := eng.Start(ctx); err != nil {
		return fail(fmt.Errorf("启动调度器: %w", err))
	}

	// 6. 插件托管
	for _, dir := range dirs {
		name := filepath.Base(dir)
		opts := supervisor.Options{
			PluginDir: dir, RuntimeDir: runtimeDir, Logger: logger, KernelVersion: version,
			OnStateChange: pump.callback(name),
		}
		if cfg.tune != nil {
			cfg.tune(&opts)
		}
		s, err := supervisor.New(opts)
		if err != nil {
			return fail(fmt.Errorf("创建插件 %q 的 Supervisor: %w", name, err))
		}
		// 以目录名登记：它在目录内必然唯一，且清单损坏（读不出 ID）的插件也有稳定的名字。
		if err := mgr.Add(name, s); err != nil {
			return fail(err)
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
	logger.Info("收到停止信号，正在有序停机", "reason", context.Cause(ctx))
	if err := teardown("shutdown"); err != nil {
		return err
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

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/cli"
	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/config"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/gatewayclient"
	"github.com/xiaoapple0/duohelm/kernel/internal/halt"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/backfill"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/calendar"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/histupdate"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/histupdate/runner"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/intraday"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
	"github.com/xiaoapple0/duohelm/kernel/internal/remote"
	"github.com/xiaoapple0/duohelm/kernel/internal/runver"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// daemonUsage 是 daemon 子命令的用法，出现在参数错误里。
const daemonUsage = "用法: duohelm daemon --plugins-dir <目录> [--runtime-dir <目录>] [--data-dir <目录>] [--secrets-backend none|keyring|file] [--secrets-passphrase-file <路径> | --secrets-deferred-unlock] [--api=false] [--auto-setup-venv [--uv-bin <路径>] [--wheel-dir <目录>] [--python-dir <目录>] [--offline-venv]]"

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

// universeInterval 是名单服务检查“成分股是否该刷新”的间隔；是否真的取数由名单服务判断。
const universeInterval = 10 * time.Minute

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
	// SecretsDeferredUnlock 为 true（命令行 --secrets-deferred-unlock）时，file 后端以锁定态启动：不读口令文件，
	// 启动后由 [secrets.LockedStore.Unlock] 在内存中解锁（Issue #86）。只在 SecretsBackend 为 file 且没有口令文件时允许。
	SecretsDeferredUnlock bool
	// DisableAPI 为 true（命令行 --api=false）时不启动控制 API、不写状态文件；默认（零值）启动，监听 127.0.0.1 的随机端口。
	DisableAPI bool

	// AutoSetupVenv 为 true（命令行 --auto-setup-venv，默认 false）时，每个插件在拉起前先经 internal/pyenv 在
	// <DataDir>/venvs 下准备（或校验）独立环境并以它启动；失败只让该插件进入 failed。默认关闭时保持 M1 起的行为：
	// 只使用插件目录里人预先准备好的 .venv，缺失即 failed，daemon 不创建任何环境。
	AutoSetupVenv bool
	// UVBin 是 uv 可执行文件路径（--uv-bin，仅 AutoSetupVenv 时有效）；空表示按“可执行文件同目录随附 → PATH”定位。
	UVBin string
	// WheelDir 是本地 wheel 目录（--wheel-dir，仅 AutoSetupVenv 时有效），经 uv --find-links 使用，必须是已存在的目录。
	WheelDir string
	// PythonDir 是随包内置的受管 Python 目录（--python-dir，仅 AutoSetupVenv 时有效，必须是已存在的目录）：给出后 uv 只使用其中的
	// python-build-standalone，不用系统 Python、不下载（UV_PYTHON_PREFERENCE=only-managed、UV_PYTHON_DOWNLOADS=never）。
	PythonDir string
	// OfflineVenv 为 true（--offline-venv，仅 AutoSetupVenv 时有效）时 uv 以离线模式同步（--offline --no-index）。
	OfflineVenv bool

	// tune 在创建每个 Supervisor 之前调整它的选项（测试用来放宽冷启动的握手时限）；nil 表示不调整。
	// 它在 daemon 装配好 OnStateChange 之后调用，测试若覆盖 OnStateChange 就会让审计与事件失效，由测试自己负责。
	tune func(*supervisor.Options)
	// ready 在全部插件已发起启用（StartAll 返回）、控制 API 已启动之后调用一次，交出 [daemonReady]；回调必须立即返回。
	ready func(daemonReady)
	// setupScheduler 在调度器启动之前调用，交出 handler 注册表（测试用它注册测试 handler；此时 daemon 已注册历史行情更新
	// [runner.TaskID]）；nil 表示不调用。
	setupScheduler func(*scheduler.Registry)
	// openSecrets 替换 secrets.Open（测试用它避开真实系统密钥库）；nil 表示 secrets.Open。
	openSecrets func(context.Context, secrets.Options) (secrets.Store, error)
	// shutdownTimeout 覆盖 shutdownTimeout 常量（测试用，把 30 秒缩短）；0 表示用常量。
	shutdownTimeout time.Duration
	// gatewayTune 在创建网关客户端 Manager 之前调整它的配置（测试用它拉长心跳间隔，让“急停同步来自转发器而不是心跳自愈”可被区分）；nil 表示不调整。
	gatewayTune func(*gatewayclient.ManagerConfig)
	// beforeStopPlugins 在停机时、停用插件之前调用（测试用它模拟“停用插件很慢”）；nil 表示不调用。
	beforeStopPlugins func()
	// exeDir 覆盖“随附 uv 所在目录”（测试用，避免依赖测试二进制所在目录）；空表示可执行文件所在目录。
	exeDir string
	// remoteTune 在创建远程管理控制器之前调整它的选项（测试用它注入时钟、缩短风险日志间隔与停止超时）；nil 表示不调整。
	remoteTune func(*remoteControllerOptions)
	// calendarTune 在打开交易日历之前调整它的选项（测试用它替换数据来源与时钟）；nil 表示不调整。
	// 它只作用于日历服务：调度引擎与任务适配器仍用系统时间。
	calendarTune func(*calendar.Options)
	// universeTune 在打开名单服务之前调整它的选项（测试用它替换成分股来源、时间与节拍）；nil 表示不调整。
	universeTune func(*universe.Options)
	// historyUpdateTune 在创建历史行情更新任务之前调整它的来源与选项（测试用它替换来源、名单与时钟）；nil 表示不调整。
	// Options.Items 在它返回之后才填入，所以取数走的仍是真实的 histupdate.Updater。
	historyUpdateTune func(src *histupdate.Source, opts *runner.Options)
	// intradayTune 在创建盘中行情服务之前调整它的选项（测试用它注入时钟、日历与名单）；nil 表示不调整。
	intradayTune func(*intraday.Options)
	// backfillTune 在创建当天 K 线补缺服务之前调整它的选项（测试用它注入时钟）；nil 表示不调整。
	backfillTune func(*backfill.Options)
}

// daemonReady 是 ready 钩子交出的、daemon 已装配好的组件（只供测试）。API 未启动（--api=false）时 APIState 为零值。
type daemonReady struct {
	Manager *supervisor.Manager
	// APIState 是控制 API 写进状态文件的内容（地址与 Token）。测试之外不得把 Token 写进日志。
	APIState apistate.State
	// DataDir 是数据目录的绝对路径。
	DataDir string
	// Market 是已打开的行情库（测试用它读写 marketdata.db）；随主库一起在停机时关闭。
	Market *store.Market
	// History 是历史行情的唯一入口（经 supervisor 取得插件连接），停机时在停用插件之前关闭。
	History *history.Client
	// Calendar 是交易日历服务（调度引擎与任务适配器共用），停机时在历史行情入口之前关闭。
	Calendar *calendar.Service
	// Universe 是名单服务（沪深 300 成分股与自选名单），停机时在历史行情入口之前关闭。
	Universe *universe.Service
	// Intraday 是盘中行情服务，停机时在断开网关之后最先关闭、早于停用插件。
	Intraday *intraday.Service
	// Tasks 与 Engine 让测试登记任务并让引擎重新装载（Reload）。
	Tasks  *scheduler.Store
	Engine *scheduler.Engine
	// Gateways 是跨机网关客户端管理器（Issue #85 G3b-1）；测试用它观察网关状态。
	Gateways *gatewayclient.Manager
	// LockedSecrets 是以 --secrets-deferred-unlock 启动时的锁定态密钥库（供测试驱动 Unlock / Lock）；其他情况为 nil。
	LockedSecrets *secrets.LockedStore
	// Bus 是 daemon 的事件总线（测试用它订阅 secrets.lock_state 等事件）。
	Bus *eventbus.Bus
	// Remote 是远程网页管理的热生效控制器（Issue #86 R3a-2）：本机 RemoteAdminService（R3b）经它启停；测试直接调用它。
	Remote *remoteController
	// RemoteStore 是远程管理配置与设备存储（测试用它写 remote_settings 再经 Remote.Reconfigure 热生效；R3b 的本机 RemoteAdminService 同样如此）。
	RemoteStore *remote.Store
}

// validateSecretsFlags 校验密钥库后端、口令文件与延迟解锁的组合：未知后端、file 既没有口令文件也没有 --secrets-deferred-unlock、
// 其他后端多给口令文件或延迟解锁、口令文件与延迟解锁同时给出都是用法错误，不静默忽略
// （给了口令文件却没有用上，会让人误以为密钥文件受它保护；同时给出两者则不知道该信哪个）。
func validateSecretsFlags(backend, passphraseFile string, passphraseSet, deferredUnlock bool) error {
	switch backend {
	case secretsBackendNone, secretsBackendKeyring:
		if passphraseSet || passphraseFile != "" {
			return usagef("--secrets-passphrase-file 只在 --secrets-backend file 时使用（当前后端 %q）\n%s", backend, daemonUsage)
		}
		if deferredUnlock {
			return usagef("--secrets-deferred-unlock 只在 --secrets-backend file 时使用（当前后端 %q）\n%s", backend, daemonUsage)
		}
	case secretsBackendFile:
		hasFile := passphraseSet || passphraseFile != ""
		switch {
		case deferredUnlock && hasFile:
			return usagef("--secrets-deferred-unlock 与 --secrets-passphrase-file 不能同时使用（延迟解锁不读口令文件）\n%s", daemonUsage)
		case deferredUnlock:
		case strings.TrimSpace(passphraseFile) == "":
			return usagef("--secrets-backend file 必须同时指定非空白的 --secrets-passphrase-file，或使用 --secrets-deferred-unlock 以锁定态启动\n%s", daemonUsage)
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
	fs.BoolVar(&cfg.SecretsDeferredUnlock, "secrets-deferred-unlock", false, "密钥库以锁定态启动，稍后在内存中解锁（仅 --secrets-backend file 且不给 --secrets-passphrase-file）")
	fs.BoolVar(&cfg.AutoSetupVenv, "auto-setup-venv", false, "拉起每个插件前自动准备其独立 Python 环境（默认 false；环境放 <数据目录>/venvs）")
	fs.StringVar(&cfg.UVBin, "uv-bin", "", "uv 可执行文件路径（仅 --auto-setup-venv；默认先找可执行文件同目录随附的 uv，再查 PATH）")
	fs.StringVar(&cfg.WheelDir, "wheel-dir", "", "本地 wheel 目录（仅 --auto-setup-venv；经 uv --find-links 使用）")
	fs.StringVar(&cfg.PythonDir, "python-dir", "", "随包内置的受管 Python 目录（仅 --auto-setup-venv；uv 只用其中的 Python，不用系统 Python、不下载）")
	fs.BoolVar(&cfg.OfflineVenv, "offline-venv", false, "自动准备环境时以离线模式运行 uv（仅 --auto-setup-venv）")
	enableAPI := fs.Bool("api", true, "是否启动控制 API（默认开启；--api=false 关闭，不写状态文件）")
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
	if err := validateSecretsFlags(cfg.SecretsBackend, cfg.SecretsPassphraseFile, set["secrets-passphrase-file"], cfg.SecretsDeferredUnlock); err != nil {
		return daemonConfig{}, err
	}
	if err := validateVenvFlags(cfg.AutoSetupVenv, cfg.UVBin, cfg.WheelDir, cfg.PythonDir, set["uv-bin"], set["wheel-dir"], set["python-dir"], cfg.OfflineVenv); err != nil {
		return daemonConfig{}, err
	}
	cfg.DisableAPI = !*enableAPI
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

// resolveDataDir 返回数据目录的绝对路径：显式给出的按原样取绝对路径，省略时用 [apistate.DefaultDataDir]
// （<os.UserConfigDir()>/duohelm，与 CLI / TUI 共用同一实现，避免两边默认值漂移）。
// 目录本身的创建与权限校验由 store.Open 负责，这里不要求它已存在。
// 取不到用户配置目录（HOME 等环境变量缺失）是运行期错误：不退化到当前目录或临时目录。
func resolveDataDir(dir string) (string, error) {
	// 空串表示“用默认值”；纯空白不是（命令行层已拒绝，这里对直接构造 daemonConfig 的调用方再把一道关）。
	if dir != "" && strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("数据目录不能为空白")
	}
	if dir == "" {
		def, err := apistate.DefaultDataDir()
		if err != nil {
			return "", err
		}
		dir = def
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

// openSecretsFor 按参数打开密钥库；none 时不打开任何东西，返回 (nil, nil)。后端名由调用方（cfg.SecretsBackend）写入 kernel.start 审计与日志。
//
// 延迟解锁（--secrets-deferred-unlock）时返回锁定态的 [secrets.LockedStore]：不读口令文件、不碰 secrets.enc，onChange 是锁态变化回调。
func openSecretsFor(ctx context.Context, cfg daemonConfig, dataDir string, onChange func(locked bool)) (secrets.Store, error) {
	if cfg.SecretsBackend == secretsBackendNone {
		return nil, nil
	}
	if cfg.SecretsDeferredUnlock {
		ls, err := secrets.OpenLocked(secrets.LockedOptions{DataDir: dataDir, OnStateChange: onChange})
		if err != nil {
			return nil, err // 不返回带类型的 nil *LockedStore
		}
		return ls, nil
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
//  2. audit.Verify：链校验失败即拒绝启动（Fail-Closed），错误里带第一个出错的 seq；链校验通过后经 st.OpenMarket 打开行情库 marketdata.db 并迁移，失败同样拒绝启动（此时还没有写 kernel.start）；
//  3. 按 --secrets-backend 打开密钥库（none 跳过；--secrets-deferred-unlock 时以锁定态创建、不读口令文件）：口令错误、文件损坏、系统密钥库不可用都在这里失败，此时还没有写 kernel.start；
//  4. runver.Record 比较上次启动的版本，版本变化就在同一个写事务里更新记录并写审计 kernel.updated（from_version、to_version，Issue #87 P8.2c，记录行不合法即拒绝启动）；
//     再写审计 kernel.start（version、schema_version、keyring_backend）；
//  5. 创建事件总线，halt.Open 读出全局急停状态（行不合法即拒绝启动，Fail-Closed），读取 config 的 kernel/plugins.disabled
//     （值不是合法的 JSON 字符串数组即拒绝启动，键不存在是空列表），创建历史行情入口（history.Client，此时只构造、不调用插件），
//     打开名单服务（universe.Open，只读本地数据；自选名单的配置值不合法或行情库读取失败即拒绝启动，本地成分股内容不合法
//     不拒绝启动），
//     打开交易日历（calendar.Open，只读本地行情库、不联网；日历缺失或损坏不拒绝启动），
//     创建历史行情更新任务（histupdate.Updater 经上述入口取数、runner.Runner 遍历名单）并注册它的 handler，用
//     scheduler.Store.Ensure 登记任务（首次启动写一条 scheduler.task.upsert 审计，重启不写），
//     启动调度器（日历为上述交易日历、Gate 为急停控制器，历史行情更新任务超时 4 小时）；
//  6. 启动插件托管，每个 Supervisor 的 OnStateChange 经 statePump 写 plugin.state 审计并发布 plugin.state 事件；
//     plugins.disabled 里的插件仍登记进 Manager（状态 off），只是不启动；之后启动交易日历的更新协程（calendar.Start），
//     日历内容变化时它调用 Engine.Reload；再启动名单服务的成分股刷新协程（universe.Start，节拍间隔 universeInterval）与
//     盘中行情服务（intraday.Service.Start，只启动协程、不等行情）与当天 K 线补缺（backfill.Service.Start，只启动协程）；
//  7. 创建远程网页管理的热生效控制器（remoteController，Issue #86 R3a-2；此时只构造，不读库、不监听），随后启动控制 API（kernel/internal/api）并写状态文件
//     <数据目录>/api.json（--api=false 时跳过）。控制 API 同时挂载本机专用的 RemoteAdminService（Issue #86 R3b，remoteAdminAdapter），它经控制器启停远程服务；
//  8. 按 remote_settings 启动远程服务：仅当 remote_settings.enabled = 1 才监听 HTTPS，默认不监听；
//     启动失败只记日志、远程保持关闭，不让 daemon 退出（--api=false 时远程仍可按配置启动，它与本机控制 API 独立，只共享同一份 handler 选项与 PluginLock）。
//
// 跨机网关（Issue #85 G3b-1）在第 5 步的急停状态就绪之后装配：gatewayclient.Manager 读出已配对网关并为每个已启用的网关启动常驻连接
// （密钥库不可用时全部为 locked，不连接；读不到网关列表或行不合法即拒绝启动），急停控制器的 kernel.halt 事件经 haltForwarder
// 转给它，急停与解除时向在线网关推送 SyncSafetyState；控制 API 的 ListGateways / PairGateway / UnpairGateway 经 gatewayAdapter 接到它。
// --api=false 时仍保持已配对网关的连接与急停同步，只是没有配对入口。
//
// 停机：关闭远程服务（最先：先取消远程长流与会话、再停监听，不再接受远程操作）→ 关闭控制 API（不再接受本机客户端操作，并删除状态文件）→ 停止急停转发并有序断开全部网关连接（Manager.Close 等待常驻协程退出）→ 关闭当天 K 线补缺（取消进行中的查询并等协程退出，必须早于停用插件）→ 关闭盘中行情服务（按“主动结束”写入已走完的 K 线，必须早于停用插件，否则停插件造成的断流会被当作断线、撤销刚走完的那一分钟）→ 关闭历史行情更新任务（取消正在进行的运行并等它返回）→ 关闭交易日历服务（取消取数并等更新协程退出，之后不再取数、写库或 Reload）→ 关闭名单服务（取消取数并等刷新协程退出）→ 关闭历史行情入口（拒绝新调用、取消进行中的调用并等它结束）→ 停用插件 → 排空 plugin.state 队列 → scheduler.Stop → 关闭事件总线
// → 写审计 kernel.stop → 关闭密钥库 → 关闭 store（依次关闭行情库、主库，再释放锁）。
// 以后使用行情库的服务必须在 st.Close() 之前停止。
// 某一步失败不跳过后面的步骤，错误合并后返回；kernel.stop 只在 kernel.start 已写入时写（启动在第 4 步之后失败也会写）。
//
// 无法再静默的目录参数错误（插件目录、runtime 目录、重复插件 ID）在打开数据目录之前就返回，不留下任何副作用。
// 进程树管理只经 supervisor：本包不直接依赖 proctree。单个插件启动失败（清单损坏、缺 .venv、不兼容……）
// 只记日志、不影响其他插件，也不让 daemon 退出。默认（不带 --auto-setup-venv）daemon 不创建插件的 .venv：
// 缺环境的插件直接进入 failed；带 --auto-setup-venv 时每个插件拉起前经 internal/pyenv 准备数据目录里的独立环境（见 venvsetup.go）。
func runDaemon(parent context.Context, cfg daemonConfig, logger *slog.Logger) (err error) {
	// ctx 在收到停止信号（parent 被取消）或控制 API 的 Shutdown RPC 受理后被取消，二者走同一条有序停机路径（teardown）。
	ctx, cancelCause := context.WithCancelCause(parent)
	defer cancelCause(nil)
	if cfg.SecretsBackend == "" {
		cfg.SecretsBackend = secretsBackendNone
	}
	if err := validateSecretsFlags(cfg.SecretsBackend, cfg.SecretsPassphraseFile, cfg.SecretsPassphraseFile != "", cfg.SecretsDeferredUnlock); err != nil {
		return err
	}
	if err := validateVenvFlags(cfg.AutoSetupVenv, cfg.UVBin, cfg.WheelDir, cfg.PythonDir, cfg.UVBin != "", cfg.WheelDir != "", cfg.PythonDir != "", cfg.OfflineVenv); err != nil {
		return err
	}
	pluginsDir, err := resolveDir("plugins-dir", cfg.PluginsDir)
	if err != nil {
		return err
	}
	wheelDir := ""
	if cfg.AutoSetupVenv && cfg.WheelDir != "" {
		if wheelDir, err = resolveDir("wheel-dir", cfg.WheelDir); err != nil {
			return err
		}
	}
	pythonDir := ""
	if cfg.AutoSetupVenv && cfg.PythonDir != "" {
		if pythonDir, err = resolveDir("python-dir", cfg.PythonDir); err != nil {
			return err
		}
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

	// 行情库（仍属第 2 步）。放在写 kernel.start 之前：打不开就拒绝启动，不会留下没有对应 kernel.stop 的记录；由 st.Close 一起关闭。
	market, err := st.OpenMarket(ctx)
	if err != nil {
		return fmt.Errorf("打开数据目录 %q 的行情库，拒绝启动: %w", dataDir, err)
	}
	logger.Info("行情库已打开", "file", store.MarketDBFileName)

	// 3. 密钥库
	var lockHook lockStateHook // 回调在事件总线与审计就绪后才接上（见 secrets 延迟解锁的装配）
	sec, err := openSecretsFor(ctx, cfg, dataDir, lockHook.fire)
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

	lockedSec, _ := sec.(*secrets.LockedStore) // 延迟解锁时非 nil：锁定态启动，口令稍后在内存中提供

	// 4. kernel.updated（版本与上次启动不同时补写）与 kernel.start。updated 先于 start：它失败时内核尚未宣告启动，
	// 不会留下没有对应 kernel.stop 的 kernel.start；记录与审计在同一个写事务里，失败整体回滚，下次启动重试。
	schemaVer, err := schemaVersion(ctx, st)
	if err != nil {
		return err
	}
	rv, err := runver.Record(ctx, st, alog, kernelActor, version)
	if err != nil {
		return fmt.Errorf("记录运行版本: %w", err)
	}
	if rv.Changed {
		logger.Info("内核版本已变化，已写 kernel.updated 审计", "from_version", rv.Previous, "to_version", version)
	}
	startPayload := map[string]any{
		"version":         version,
		"schema_version":  schemaVer,
		"keyring_backend": cfg.SecretsBackend,
	}
	if lockedSec != nil {
		// 键名不得含 secret / passphrase 等子串（audit 会按键名脱敏）。
		startPayload["keyring_locked"] = true
		startPayload["keyring_deferred_unlock"] = true
	}
	if _, err := alog.Append(ctx, audit.Entry{Actor: kernelActor, Action: "kernel.start", Payload: startPayload}); err != nil {
		return fmt.Errorf("写入 kernel.start 审计: %w", err)
	}
	logger.Info("内核已启动", "version", version, "data_dir", dataDir, "schema_version", schemaVer, "keyring_backend", cfg.SecretsBackend)
	if lockedSec != nil {
		logger.Warn("密钥库以锁定态启动（--secrets-deferred-unlock）：访问密钥库返回 ErrLocked，已配对网关保持 locked，直到在内存中解锁")
	}

	// 从这里起 kernel.start 已落库：任何返回路径都必须经 teardown 写 kernel.stop。
	var (
		bus   = eventbus.New(eventbus.Options{})
		pump  = newStatePump(context.WithoutCancel(ctx), alog, bus, logger)
		eng   *scheduler.Engine
		mgr   = supervisor.NewManager()
		srv   *api.Server
		rctl  *remoteController
		hist  *history.Client
		cal   *calendar.Service
		uni   *universe.Service
		upd   *runner.Runner
		intra *intraday.Service
		bfill *backfill.Service

		gwMgr *gatewayclient.Manager
		fwd   *haltForwarder
		ufwd  *secretsUnlockForwarder
	)
	// 收尾预算：停机阶段脱离已取消的 ctx 做的动作（控制 API 关闭、scheduler.Stop、kernel.stop）各自的上限。
	shutdownBudget := shutdownTimeout
	if cfg.shutdownTimeout > 0 {
		shutdownBudget = cfg.shutdownTimeout
	}
	teardown := func(reason string) error {
		var errs []error
		// 远程网页管理最先关闭（它是暴露面最大的入口）：先取消它的活跃长流、关闭监听器与全部连接，再关闭本机控制 API；
		// Close 之后任何并发的启动 / 重新配置请求都被拒绝，不会在停机过程中重新打开监听。
		if rctl != nil {
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
			if e := rctl.Close(rctx); e != nil {
				errs = append(errs, fmt.Errorf("关闭远程管理服务: %w", e))
			}
			rcancel()
		}
		// 其次关闭控制 API：之后不再接受客户端操作，也不会有新的写操作与停机交错；它先取消活跃的事件流再关闭 HTTP 服务并删除状态文件。
		if srv != nil {
			actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
			if e := srv.Shutdown(actx); e != nil {
				errs = append(errs, fmt.Errorf("关闭控制 API: %w", e))
			}
			acancel()
		}
		// 其次停止急停转发并有序断开网关：此后没有任何东西会再向网关推送状态或使用密钥库与数据库；
		// 网关侧检测到心跳中断后自行进入失联保护，这正是内核停机时期望的结果。
		if fwd != nil {
			fwd.close()
		}
		if ufwd != nil {
			ufwd.close()
		}
		if gwMgr != nil {
			gwMgr.Close()
		}
		// 当天 K 线补缺先停：它取消进行中的查询、丢弃结果，之后不再读账本。必须早于停用插件，否则进行中的查询是
		// 被插件停用断开的，而不是由补缺自己取消。
		if bfill != nil {
			bctx, bcancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
			if e := bfill.Close(bctx); e != nil {
				errs = append(errs, fmt.Errorf("关闭当天 K 线补缺: %w", e))
			}
			bcancel()
		}
		// 盘中行情随后停，必须早于停用插件：它按“主动结束”收尾、写入已走完的 K 线；晚于插件停止的话，停插件造成的
		// 断流会被当作断线，刚走完的那一分钟会被撤销。
		if intra != nil {
			ictx, icancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
			if e := intra.Close(ictx); e != nil {
				errs = append(errs, fmt.Errorf("关闭盘中行情: %w", e))
			}
			icancel()
		}
		// 历史行情更新先停：它经名单与历史行情入口取数，停机中途不能让它看到入口已关闭，也不能让它的重试等待拖满
		// 调度器的停机预算。
		if upd != nil {
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
			if e := upd.Close(rctx); e != nil {
				errs = append(errs, fmt.Errorf("关闭历史行情更新: %w", e))
			}
			rcancel()
		}
		// 交易日历是历史行情入口的调用方，先停它：之后停调度器、关行情库时不会再有取数、写库或 Reload。
		if cal != nil {
			cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
			if e := cal.Close(cctx); e != nil {
				errs = append(errs, fmt.Errorf("关闭交易日历服务: %w", e))
			}
			ccancel()
		}
		// 名单服务同样是历史行情入口的调用方，在入口之前停。
		if uni != nil {
			uctx, ucancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
			if e := uni.Close(uctx); e != nil {
				errs = append(errs, fmt.Errorf("关闭名单服务: %w", e))
			}
			ucancel()
		}
		// 在停用插件之前关闭历史行情入口：进行中的调用在这里取消并结束，不与插件停用和行情库关闭交错。
		// 超时只记入错误，后面的步骤照常进行。
		if hist != nil {
			hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
			if e := hist.Close(hctx); e != nil {
				errs = append(errs, fmt.Errorf("关闭历史行情入口: %w", e))
			}
			hcancel()
		}
		if cfg.beforeStopPlugins != nil {
			cfg.beforeStopPlugins()
		}
		if e := mgr.StopAll(); e != nil {
			errs = append(errs, fmt.Errorf("停用插件: %w", e))
		}
		pump.close() // 停用过程中产生的状态变化全部写完审计、发布之后，才停调度器与总线
		// 收尾预算在插件停用与队列排空之后才开始计时：单个插件的 Shutdown 时限就可达 30 秒，
		// 若在此之前计时，慢停的插件会让 scheduler.Stop 与 kernel.stop 因 DeadlineExceeded 失败。
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
		defer cancel()
		if eng != nil {
			if e := eng.Stop(sctx); e != nil {
				errs = append(errs, fmt.Errorf("停止调度器: %w", e))
			}
		}
		bus.Close()
		lockHook.set(nil) // 等进行中的锁态回调写完审计；此后 kernel.stop 之后不会再有 secrets.lock_state 审计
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

	// 5. 全局急停、停用列表、事件总线（上面已创建）与调度器
	haltCtl, err := halt.Open(ctx, st, alog, bus, nil)
	if err != nil {
		return fail(fmt.Errorf("打开全局急停状态，拒绝启动: %w", err))
	}
	if hs := haltCtl.State(); hs.Halted {
		logger.Warn("全局急停处于生效状态：调度器触发将被拦截，直到解除", "since_ns", hs.SinceNs, "reason", hs.Reason, "by_client", hs.ByClient)
	}
	// 锁定态时网关客户端不得拿到密钥库：Secrets 为 nil 才会让所有网关处于 locked 且不连接；解锁后经 secretsUnlockForwarder 换上。
	gwSecrets := sec
	if lockedSec != nil {
		if _, locked := lockedSec.Status(); locked {
			gwSecrets = nil
		}
	}
	gwCfg := gatewayclient.ManagerConfig{
		Store: st, Audit: alog, Secrets: gwSecrets, Bus: bus, Logger: logger,
		HaltState: func() bool { return haltCtl.State().Halted },
	}
	if cfg.gatewayTune != nil {
		cfg.gatewayTune(&gwCfg)
	}
	gwMgr, err = gatewayclient.NewManager(gwCfg)
	if err != nil {
		return fail(fmt.Errorf("创建网关客户端: %w", err))
	}
	fwd = startHaltForwarder(bus, gwMgr)
	if lockedSec != nil {
		ufwd = startSecretsUnlockForwarder(ctx, bus, gwMgr, lockedSec, logger)
		lockHook.set(lockStateRecorder(ctx, alog, bus, logger))
	}
	if err := gwMgr.Start(ctx); err != nil {
		return fail(fmt.Errorf("读取已配对网关，拒绝启动: %w", err))
	}
	cfgStore := config.New(st, alog, nil)
	disabledNames, err := loadDisabled(ctx, cfgStore)
	if err != nil {
		return fail(err)
	}
	disabled := newDisabledList(cfgStore, disabledNames)
	for _, n := range disabledNames {
		if !slices.ContainsFunc(dirs, func(d string) bool { return filepath.Base(d) == n }) {
			logger.Warn("plugins.disabled 里的插件在插件目录中不存在，已忽略", "plugin", n)
		}
	}
	// 历史行情入口先于调度器创建，之后的定时任务可以直接使用它。
	hist, err = history.New(history.Options{Market: market, Connect: historyConnect(mgr.Conn), Logger: logger})
	if err != nil {
		return fail(fmt.Errorf("创建历史行情入口: %w", err))
	}
	// 名单服务同样先于调度器打开，之后的定时任务可以直接使用；刷新协程等插件发起启用之后才启动。
	// 定时器的 Stop 用 defer：它在本函数返回时执行，晚于 teardown 里的 Close。
	uniTicker := time.NewTicker(universeInterval)
	defer uniTicker.Stop()
	uniOpts := universe.Options{Config: cfgStore, Market: market, Source: hist, Logger: logger, Now: time.Now, Tick: uniTicker.C}
	if cfg.universeTune != nil {
		cfg.universeTune(&uniOpts)
	}
	uni, err = universe.Open(ctx, uniOpts)
	if err != nil {
		return fail(fmt.Errorf("打开名单服务，拒绝启动: %w", err))
	}
	// 交易日历在调度器启动之前读好（调度器启动时要据它做恢复判断）；更新协程等插件发起启用之后才启动。
	calOpts := calendar.Options{Market: market, Source: hist, Logger: logger, SourceStarting: historySourceStarting}
	if cfg.calendarTune != nil {
		cfg.calendarTune(&calOpts)
	}
	cal, err = calendar.Open(ctx, calOpts)
	if err != nil {
		return fail(fmt.Errorf("打开交易日历: %w", err))
	}
	// 盘中行情：按交易日订阅实时插件的推送、把 1 分钟 K 线写进行情库。这里只构造，全部插件发起启用之后才 Start。
	intraOpts := intraday.Options{Open: intradayOpen(mgr), Universe: uni, Calendar: cal, Bars: barstore.New(market), Logger: logger}
	if cfg.intradayTune != nil {
		cfg.intradayTune(&intraOpts)
	}
	intra, err = intraday.New(intraOpts)
	if err != nil {
		return fail(fmt.Errorf("创建盘中行情服务: %w", err))
	}
	// 当天 K 线补缺：查出盘中账本的缺口、经实时插件查询后写回。同样在全部插件发起启用之后才 Start。
	fetcher, err := backfill.NewFetcher(backfill.FetcherOptions{Connect: backfillConnect(mgr)})
	if err != nil {
		return fail(fmt.Errorf("创建当天 K 线取数入口: %w", err))
	}
	bfOpts := backfill.Options{Book: intra, Fetcher: fetcher, Bars: barstore.New(market), Logger: logger}
	if cfg.backfillTune != nil {
		cfg.backfillTune(&bfOpts)
	}
	bfill, err = backfill.New(bfOpts)
	if err != nil {
		return fail(fmt.Errorf("创建当天 K 线补缺: %w", err))
	}
	taskStore := scheduler.NewStore(st, alog, nil)
	registry := scheduler.NewRegistry()
	// 历史行情更新：启动时补跑的任务可能早于插件就绪，由它的等待重试处理。
	var updSrc histupdate.Source = hist
	updOpts := runner.Options{Universe: uni, Logger: logger}
	if cfg.historyUpdateTune != nil {
		cfg.historyUpdateTune(&updSrc, &updOpts)
	}
	updOpts.Items = histupdate.New(market, updSrc)
	upd, err = runner.New(updOpts)
	if err != nil {
		return fail(fmt.Errorf("创建历史行情更新任务: %w", err))
	}
	if err := registry.RegisterHandler(runner.TaskID, upd.Run); err != nil {
		return fail(fmt.Errorf("注册历史行情更新任务: %w", err))
	}
	if cfg.setupScheduler != nil {
		cfg.setupScheduler(registry)
	}
	if err := taskStore.Ensure(ctx, runner.Task()); err != nil {
		return fail(fmt.Errorf("登记历史行情更新任务: %w", err))
	}
	eng, err = scheduler.NewEngine(scheduler.Options{
		Store:       taskStore,
		Registry:    registry,
		Calendar:    cal,
		Bus:         bus,
		Gate:        haltCtl,
		TaskTimeout: historyUpdateTimeout,
		Logger:      logger,
	})
	if err != nil {
		return fail(fmt.Errorf("创建调度器: %w", err))
	}
	if err := eng.Start(ctx); err != nil {
		return fail(fmt.Errorf("启动调度器: %w", err))
	}

	// 6. 插件托管。plugins.disabled 里的插件也登记进 Manager（状态 off，客户端能看到并重新启用），但不参与 StartAll：
	// Manager.StartAll 启动全部已登记的插件，所以它们在 StartAll 之后才登记（此前没有任何东西能操作它们，控制 API 在最后才启动）。
	type deferredPlugin struct {
		name string
		sup  *supervisor.Supervisor
	}
	var skipped []deferredPlugin
	var venv *venvSetup
	if cfg.AutoSetupVenv {
		exeDir := cfg.exeDir
		if exeDir == "" {
			exeDir = executableDir()
		}
		venv = &venvSetup{dataDir: dataDir, uvBin: cfg.UVBin, exeDir: exeDir, wheelDir: wheelDir, pythonDir: pythonDir, offline: cfg.OfflineVenv, logger: logger}
		logger.Info("已开启插件环境自动准备", "env_root", filepath.Join(dataDir, "venvs"), "offline", cfg.OfflineVenv)
	}
	for _, dir := range dirs {
		name := filepath.Base(dir)
		opts := supervisor.Options{
			PluginDir: dir, RuntimeDir: runtimeDir, Logger: logger, KernelVersion: version,
			OnStateChange: pump.callback(name),
		}
		if cfg.tune != nil {
			cfg.tune(&opts)
		}
		if venv != nil {
			opts.CommandBuilder = venv.wrap(opts.CommandBuilder) // 在 tune 之后包装：测试替换的构造器同样先经环境准备
		}
		s, err := supervisor.New(opts)
		if err != nil {
			return fail(fmt.Errorf("创建插件 %q 的 Supervisor: %w", name, err))
		}
		if disabled.has(name) {
			logger.Info("插件已被用户停用（plugins.disabled），保持 off，不启动", "plugin", name)
			skipped = append(skipped, deferredPlugin{name, s})
			continue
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
	for _, d := range skipped {
		if err := mgr.Add(d.name, d.sup); err != nil {
			return fail(err)
		}
	}
	// 插件还没启动好时取数立即返回 ErrUnavailable、不占请求次数，由日历服务退避重试。
	if err := cal.Start(eng.Reload); err != nil {
		return fail(fmt.Errorf("启动交易日历更新: %w", err))
	}
	// 插件还没启动好时这一次取数失败，下一个节拍再取。
	uni.Start()
	// 只启动协程，不等行情；插件没装、停用或崩溃都只影响盘中行情本身。
	if err := intra.Start(); err != nil {
		return fail(fmt.Errorf("启动盘中行情: %w", err))
	}
	// 在盘中行情之后启动；只启动协程，不等查询。
	if err := bfill.Start(); err != nil {
		return fail(fmt.Errorf("启动当天 K 线补缺: %w", err))
	}

	// 7. 控制 API：全部插件与调度器就绪之后才开放，客户端看到的永远是完整装配好的内核。
	// 本机控制 API 与远程网页管理共用同一套适配器、同一把 PluginLock（二者读改写同一份停用列表）与同一把 WatchlistLock。
	plugins := &pluginAdapter{mgr: mgr, disabled: disabled}
	auditor := &auditAdapter{log: alog}
	halts := &haltAdapter{ctl: haltCtl}
	pluginLock := &sync.Mutex{}
	startedAt := time.Now()
	handlerOpts := api.HandlerOptions{
		KernelVersion: version, StartedAt: startedAt, Logger: logger,
		Halt: halts, Plugins: plugins, Tasks: &taskAdapter{store: taskStore, cal: cal, now: time.Now}, Audit: auditor,
		PluginCtl: plugins, Disabled: disabled, Recorder: auditor, HaltCtl: halts, Events: &eventAdapter{bus: bus},
		Gateways: &gatewayAdapter{mgr: gwMgr, log: logger}, PluginLock: pluginLock,
		Watchlist: &watchlistAdapter{uni: uni}, WatchlistLock: &sync.Mutex{},
	}
	// 8a. 远程网页管理（Issue #86）的存储与热生效控制器（先于本机控制 API 创建：RemoteAdminService 经它启停；此时只构造，不读库、不监听）。
	// remote_settings.enabled == 1 才监听（8b），默认关闭、不占任何端口。
	// 它启动失败（端口被占用、证书无效、配置行不合法）只记错误日志并保持关闭：远程只是附加的访问面，不应让内核起不来，
	// 而“状态未知时绝不监听”由控制器保证；本机 CLI 仍可经控制 API 管理（运行中改配置经 remoteController.Reconfigure 热生效）。
	remoteStore, err := remote.New(st, alog, nil)
	if err != nil {
		return fail(fmt.Errorf("创建远程管理存储: %w", err))
	}
	var secUnlocker remote.SecretsUnlocker // 只有锁定态启动时才有可远程解锁的密钥库（避免装入带类型的 nil）
	if lockedSec != nil {
		secUnlocker = lockedSec
	}
	rctlOpts := remoteControllerOptions{
		Store: remoteStore, DataDir: dataDir, Logger: logger, Secrets: secUnlocker,
		NewAPI: func(streamCtx context.Context) (string, http.Handler) {
			o := handlerOpts
			o.StreamContext = streamCtx
			return api.NewServiceHandler(o)
		},
		Inject: remoteAuditInjector,
	}
	if cfg.remoteTune != nil {
		cfg.remoteTune(&rctlOpts)
	}
	rctl, err = newRemoteController(rctlOpts)
	if err != nil {
		return fail(fmt.Errorf("创建远程管理控制器: %w", err))
	}
	var apiState apistate.State
	if cfg.DisableAPI {
		logger.Info("控制 API 已关闭（--api=false）：不监听端口，不写状态文件")
	} else {
		srv, err = api.Serve(api.Options{
			DataDir: dataDir, KernelVersion: version, StartedAt: startedAt, Logger: logger,
			Halt: halts, Plugins: plugins, Tasks: handlerOpts.Tasks, Audit: auditor,
			PluginCtl: plugins, Disabled: disabled, Recorder: auditor, HaltCtl: halts, Events: handlerOpts.Events,
			Gateways: handlerOpts.Gateways, PluginLock: pluginLock,
			Watchlist: handlerOpts.Watchlist, WatchlistLock: handlerOpts.WatchlistLock,
			// Shutdown RPC 只挂在本机回环控制 API 上：它取消 ctx 触发与 SIGTERM 相同的有序停机；远程端口复用的 NewServiceHandler 没有它。
			Shutdown: shutdownTrigger{cancel: cancelCause},
			// 本机专用的 RemoteAdminService 只挂在这个回环 API 上；远程端口复用的 NewServiceHandler 不含它。
			RemoteAdmin: newRemoteAdminAdapter(remoteStore, rctl, alog, logger),
		})
		if err != nil {
			return fail(fmt.Errorf("启动控制 API: %w", err))
		}
		apiState = srv.State()
	}

	// 8b. 按 remote_settings 启动远程服务（默认关闭）。
	// 本机 RemoteAdminService 在 Serve 之后即可调用：它抢先 Enable 时控制器已在运行，Start 返回 errRemoteRunning，属正常。
	if err := rctl.Start(ctx); err != nil && !errors.Is(err, errRemoteRunning) {
		logger.Error("远程管理服务未启动（配置读取或启动失败），保持关闭", "error", err)
	}

	logger.Info("daemon 已启动", "plugins_dir", pluginsDir, "plugins", len(dirs), "api_addr", apiState.Addr)
	if cfg.ready != nil {
		cfg.ready(daemonReady{
			Manager: mgr, APIState: apiState, DataDir: dataDir, Market: market, History: hist, Calendar: cal, Universe: uni, Intraday: intra, Tasks: taskStore, Engine: eng, Gateways: gwMgr, LockedSecrets: lockedSec, Bus: bus,
			Remote: rctl, RemoteStore: remoteStore,
		})
	}

	<-ctx.Done()
	logger.Info("收到停止请求，正在有序停机", "reason", context.Cause(ctx))
	if err := teardown("shutdown"); err != nil {
		return err
	}
	logger.Info("daemon 已停止，全部插件已停用")
	return nil
}

// historyUpdateTimeout 是调度引擎的任务级超时：历史行情更新逐只取数，需要远长于默认值的时间；其他任务返回 0，
// 继续用默认值。
func historyUpdateTimeout(t scheduler.Task) time.Duration {
	if t.Handler == runner.TaskID {
		return runner.Timeout
	}
	return 0
}

// errShutdownRequested 是控制 API 的 Shutdown RPC 取消 daemon 上下文时给出的原因（context.Cause）。
var errShutdownRequested = errors.New("收到控制 API 的 Shutdown 请求")

// shutdownTrigger 把 Shutdown RPC 接到 daemon 的有序停机：取消 runDaemon 的上下文，之后与收到 SIGTERM 完全相同。
// 它只取消、不等待（RequestShutdown 在请求处理路径上调用，而停机流程要等该请求结束才能关闭控制 API）。
type shutdownTrigger struct{ cancel context.CancelCauseFunc }

func (t shutdownTrigger) RequestShutdown(string) { t.cancel(errShutdownRequested) }

// shutdownSignals 是触发有序停机的信号。Windows 上 os.Interrupt 对应 Ctrl+C / Ctrl+Break，
// SIGTERM 对应控制台关闭、注销与关机事件（Go 运行时的映射）。
var shutdownSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

// notifyShutdown 返回在收到 shutdownSignals 之一时被取消的上下文。stop 注销信号处理，调用方在 run 返回后调用。
// 信号处理在 run 返回前一直保持注册：停机过程中再来的信号只是重复取消，不会打断有序停用；
// 停用的总耗时由各插件的 Shutdown 超时与进程树强杀兜底，是有界的。
func notifyShutdown(parent context.Context) (ctx context.Context, stop context.CancelFunc) {
	return signal.NotifyContext(parent, shutdownSignals...)
}

// usageError 表示命令行用法错误（退出码 2），区别于运行期失败（退出码 1）；它与 kernel/cli 的用法错误是同一个类型。
type usageError = cli.UsageError

func usagef(format string, a ...any) error { return cli.Usagef(format, a...) }

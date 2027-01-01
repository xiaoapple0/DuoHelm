package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"google.golang.org/grpc"

	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/internal/proctree"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// 默认值：与 Issue #20 M1.7 规格一致。Options 里对应字段为 0 表示取这些默认值。
const (
	DefaultHealthInterval         = 5 * time.Second
	DefaultHealthFailureThreshold = 3
	DefaultBackoffInitial         = 1 * time.Second
	DefaultBackoffMax             = 30 * time.Second
	DefaultStableWindow           = 60 * time.Second
	DefaultMaxConsecutiveFailures = 5
	// DefaultLogLineMax 是转发给 slog 的单行输出的最大字节数，超长部分被截断（并继续消费到行尾），防止缓冲无界增长。
	DefaultLogLineMax = 64 << 10
	// DefaultDrainTimeout 是进程树清理后等待 stdout / stderr 读取协程退出的上限。
	DefaultDrainTimeout = 2 * time.Second
)

// LaunchSpec 是交给 [CommandBuilder] 的一次拉起的上下文。
type LaunchSpec struct {
	// Ctx 在 Stop / Pause 时被取消。耗时的环境准备（例如 uv sync）应监听它以便及时中断；
	// 即使构造器忽略它，supervisor 在构造器返回后也会检查取消，不会再拉起进程。
	Ctx       context.Context
	PluginDir string
	// VenvDir 是本次拉起使用的 Python 环境目录（取自 [Options.VenvDir]）；空表示 <PluginDir>/.venv。
	// 自定义构造器可以在把规格交给 [DefaultCommandBuilder] 之前改写它（例如先准备好数据目录里的环境再指向它）。
	VenvDir  string
	Manifest *manifest.Manifest
	// Launch 是该 Supervisor 的第几次拉起（从 1 开始，含失败的尝试），便于测试按次数注入不同的 mock 行为。
	Launch int
}

// CommandBuilder 构造尚未启动的插件命令，供单元测试注入轻量 mock 进程离线快跑。
//
// 约定：返回的 *exec.Cmd 不得设置 Stdin / Stdout / Stderr / SysProcAttr（supervisor 自己接管输出管道，
// 进程树相关属性由 proctree 设置）；cmd.Env 为 nil 表示继承内核环境，supervisor 随后会把本次会话的
// DUOHELM_PLUGIN_* 变量（含会话 Token）合并进去，所以构造器不得自己设置这些变量。返回错误按永久错误处理：
// 构造命令（例如找不到解释器）是确定性的，重试没有意义。
type CommandBuilder func(spec LaunchSpec) (*exec.Cmd, error)

// Options 是创建 [Supervisor] 的参数。零值字段取默认值，负值是错误（fail closed）。
type Options struct {
	// PluginDir 是插件目录（含 duohelm.toml；默认环境 .venv 也在其中，见 VenvDir），必填。
	PluginDir string
	// RuntimeDir 是会话私有目录（socket / 就绪文件）的父目录，空表示系统临时目录。
	RuntimeDir string
	// Transport 是本机传输，零值取 TCP（探针 P1 的三平台结论）。
	Transport pluginipc.Transport
	// VenvDir 是插件的 Python 环境目录（内含 bin/python 或 Scripts\python.exe），默认构造器据此取解释器；
	// 空表示 <PluginDir>/.venv（M1 起的原有行为，插件目录可写时由人 uv sync 准备）。环境与插件目录分离时
	// （插件目录位于只读安装目录，环境放数据目录）由调用方显式给出。本包不创建也不修复这个目录；
	// 纯空白是错误（fail closed），相对路径在拉起前按内核工作目录转成绝对路径。
	VenvDir string
	// CommandBuilder 为空时使用 [DefaultCommandBuilder]（VenvDir 内 python -m <entrypoint>）。
	CommandBuilder CommandBuilder
	// Logger 为空时使用 slog.Default()。插件的 stdout / stderr 与状态变化都经它输出，并带 plugin_id 属性。
	Logger *slog.Logger

	// OnStateChange 是可选的状态变化回调，为空时行为与没有这个选项完全一致。
	//
	// 约定：
	//   - 只在 [State] 值真正变化之后调用：同一状态内的字段更新（退避中的 starting → starting、LauncherPID、
	//     连续失败计数清零等）不触发；初始的 off 不算一次变化。from 是变化前的状态，to 是变化后的状态，
	//     reason 是变化后的 [Status.Reason]（已脱敏、有长度上限，不含会话 Token）。
	//   - pluginID 取变化后的 [Status.PluginID]。清单读取或解析失败时（Start 里的 reject(StateFailed, …) 路径）
	//     清单没有 ID，pluginID 是空串、to 是 [StateFailed]；回调不另传插件目录——每个 Supervisor 只托管一个
	//     PluginDir，调用方在构造时就知道它，可由闭包捕获。
	//   - 调用时不持有保护状态的内部锁（mu），回调里可以安全调用 [Supervisor.Status] / [Supervisor.WaitFor]。
	//     但由 Start / Stop / Pause 触发的变化是在它们持有的 ctl 之下同步调用的，运行协程触发的变化则在运行协程里
	//     同步调用，而 Stop / Pause 会等待运行协程退出：所以回调必须尽快返回（不得做阻塞 I/O 或长时间等待），
	//     且不得调用 Start / Stop / Pause（会死锁），也不得调用会等待状态变化的 [Manager.WaitConn]。需要做耗时处理时，回调只应把事件交给自己的队列。
	//   - 同一个 Supervisor 的回调是串行的，且按状态变化发生的先后顺序调用：每次调用的 from 等于上一次调用的 to。
	//   - 回调 panic 会被捕获并记一条错误日志，不影响插件托管与状态机。
	OnStateChange func(pluginID string, from, to State, reason string)

	// KernelVersion 写入 HandshakeRequest.kernel_version（仅诊断用），为空取 "dev"。
	KernelVersion string
	// KernelContracts 是内核支持的契约表，nil 取 manifest.KernelContracts()；非 nil 的空表表示“什么都不支持”。
	KernelContracts map[string]manifest.SemVer
	// GOOS 是用于平台兼容判定的系统名，空取 runtime.GOOS（测试可注入以覆盖其他平台）。
	GOOS string

	// 三个生命周期超时：0 取清单声明（省略时取内核默认），并始终不超过内核上限（manifest.Max*MS）。
	// 握手时限从进程拉起开始计，覆盖“等待就绪文件 + 建连 + Handshake”；.venv 的依赖安装不在其内。
	HandshakeTimeout time.Duration
	HealthTimeout    time.Duration
	ShutdownTimeout  time.Duration

	// HealthInterval 是 Health 探活间隔（默认 5s）；HealthFailureThreshold 是连续失败多少次触发重启（默认 3）。
	HealthInterval         time.Duration
	HealthFailureThreshold int

	// BackoffInitial / BackoffMax 是退避的起点与上限（默认 1s / 30s，每次翻倍：1s、2s、4s、8s、16s、30s）。
	BackoffInitial time.Duration
	BackoffMax     time.Duration
	// StableWindow：持续 active 满这么久后连续失败计数清零（默认 60s）。
	StableWindow time.Duration
	// MaxConsecutiveFailures：连续失败达到这个次数转 paused（默认 5）。
	MaxConsecutiveFailures int

	// LogLineMax 是单行输出的最大字节数（默认 64KB）；DrainTimeout 见 [DefaultDrainTimeout]。
	LogLineMax   int
	DrainTimeout time.Duration

	// startProc 仅供包内测试注入（例如让 Terminate 失败）；nil 取 [proctree.Start]。
	startProc func(ctx context.Context, cmd *exec.Cmd) (procHandle, error)
	// onActive 仅供包内测试注入：每次握手校验通过、状态即将转为 active 时调用一次，交出本次拉起的会话与已鉴权的连接，
	// 让端到端测试能直接对插件发业务 RPC（Echo 等）并校验“无 Token / 错 Token 被拒”。回调必须立即返回
	// （它在运行协程里同步执行，不持有任何锁）；conn 与 sess 只在本次拉起存活期间有效，进程重启后会收到新的一份。
	onActive func(sess *pluginipc.Session, conn *grpc.ClientConn)
}

// startProctree 是 startProc 的默认实现。出错时返回真正的 nil 接口，避免“带类型的 nil”。
func startProctree(ctx context.Context, cmd *exec.Cmd) (procHandle, error) {
	p, err := proctree.Start(ctx, cmd)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// config 是应用默认值并校验后的不可变配置。
type config struct {
	Options
	builder CommandBuilder
	logger  *slog.Logger
	start   func(ctx context.Context, cmd *exec.Cmd) (procHandle, error)
}

func newConfig(o Options) (*config, error) {
	if strings.TrimSpace(o.PluginDir) == "" {
		return nil, errors.New("supervisor: PluginDir 不能为空")
	}
	if o.VenvDir != "" && strings.TrimSpace(o.VenvDir) == "" {
		return nil, errors.New("supervisor: VenvDir 不能是纯空白（不指定请留空）")
	}
	for name, d := range map[string]time.Duration{
		"HandshakeTimeout": o.HandshakeTimeout, "HealthTimeout": o.HealthTimeout, "ShutdownTimeout": o.ShutdownTimeout,
		"HealthInterval": o.HealthInterval, "BackoffInitial": o.BackoffInitial, "BackoffMax": o.BackoffMax,
		"StableWindow": o.StableWindow, "DrainTimeout": o.DrainTimeout,
	} {
		if d < 0 {
			return nil, fmt.Errorf("supervisor: %s 不能为负（%v）", name, d)
		}
	}
	for name, n := range map[string]int{
		"HealthFailureThreshold": o.HealthFailureThreshold, "MaxConsecutiveFailures": o.MaxConsecutiveFailures, "LogLineMax": o.LogLineMax,
	} {
		if n < 0 {
			return nil, fmt.Errorf("supervisor: %s 不能为负（%d）", name, n)
		}
	}

	c := &config{Options: o, builder: o.CommandBuilder, logger: o.Logger, start: o.startProc}
	if c.start == nil {
		c.start = startProctree
	}
	if c.Transport == "" {
		c.Transport = pluginipc.TransportTCP
	}
	if _, err := pluginipc.ParseTransport(string(c.Transport)); err != nil {
		return nil, err
	}
	if c.builder == nil {
		c.builder = DefaultCommandBuilder
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
	if c.KernelVersion == "" {
		c.KernelVersion = "dev"
	}
	if c.KernelContracts == nil {
		c.KernelContracts = manifest.KernelContracts()
	} else {
		// 克隆：调用方在 New 之后修改自己的 map，不能与后台协程的读取形成数据竞争或改变已创建的 Supervisor 的行为。
		c.KernelContracts = maps.Clone(c.KernelContracts)
	}
	if c.GOOS == "" {
		c.GOOS = runtime.GOOS
	}
	setDefault(&c.HealthInterval, DefaultHealthInterval)
	setDefault(&c.BackoffInitial, DefaultBackoffInitial)
	setDefault(&c.BackoffMax, DefaultBackoffMax)
	setDefault(&c.StableWindow, DefaultStableWindow)
	setDefault(&c.DrainTimeout, DefaultDrainTimeout)
	if c.BackoffMax < c.BackoffInitial {
		c.BackoffMax = c.BackoffInitial
	}
	if c.HealthFailureThreshold == 0 {
		c.HealthFailureThreshold = DefaultHealthFailureThreshold
	}
	if c.MaxConsecutiveFailures == 0 {
		c.MaxConsecutiveFailures = DefaultMaxConsecutiveFailures
	}
	if c.LogLineMax == 0 {
		c.LogLineMax = DefaultLogLineMax
	}
	return c, nil
}

func setDefault(d *time.Duration, def time.Duration) {
	if *d == 0 {
		*d = def
	}
}

// timeouts 是某份清单对应的实际生命周期超时：Options 覆盖值优先，否则取清单（已含内核默认），
// 最后都不超过内核上限（“取内核上限与清单声明的较小值”）。
type timeouts struct{ handshake, health, shutdown time.Duration }

func (c *config) timeouts(m *manifest.Manifest) timeouts {
	eff := m.EffectiveTimeouts()
	pick := func(override, fromManifest time.Duration, limitMS int64) time.Duration {
		d := fromManifest
		if override > 0 {
			d = override
		}
		return min(d, time.Duration(limitMS)*time.Millisecond)
	}
	return timeouts{
		handshake: pick(c.HandshakeTimeout, eff.Handshake, manifest.MaxHandshakeMS),
		health:    pick(c.HealthTimeout, eff.Health, manifest.MaxHealthMS),
		shutdown:  pick(c.ShutdownTimeout, eff.Shutdown, manifest.MaxShutdownMS),
	}
}

// backoffDelay 返回第 n 次连续失败（n 从 1 开始）之后的退避时长：initial * 2^(n-1)，不超过 max，且不会溢出。
func (c *config) backoffDelay(n int) time.Duration {
	d := c.BackoffInitial
	for i := 1; i < n; i++ {
		if d >= c.BackoffMax/2 {
			return c.BackoffMax
		}
		d *= 2
	}
	return min(d, c.BackoffMax)
}

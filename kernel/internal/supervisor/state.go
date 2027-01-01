package supervisor

import (
	"errors"
	"time"
)

// State 是插件的统一状态值（6 种）。同一时刻一个插件只处于其中一种。
type State string

const (
	// StateOff：已停用（初始态，或经 Stop 正常停用后）。没有进程、没有会话目录。
	StateOff State = "off"
	// StateStarting：正在拉起进程、等待就绪文件与 Handshake；两次尝试之间的退避等待也算 starting
	// （此时 [Status.InBackoff] 为 true）。
	StateStarting State = "starting"
	// StateActive：握手成功，正常提供服务，Health 探活在运行。
	StateActive State = "active"
	// StatePaused：用户暂停（[Supervisor.Pause]），或运行期连续异常达上限后自动转入“异常暂停”
	// （[Status.AutoPaused] 为 true）。两者都不会自动重启，等待人工 [Supervisor.Start] 恢复。
	StatePaused State = "paused"
	// StateFailed：不可恢复的永久错误，不退避重试。包括清单损坏、.venv 解释器缺失、握手返回的
	// plugin_id / plugin_version / 契约与清单不符、握手被 UNAUTHENTICATED 拒绝，以及停用时进程树清理失败。
	StateFailed State = "failed"
	// StateIncompatible：在拉起进程之前就判定出的不兼容，原因见 [Status.Incompatible]：
	// 契约版本不满足，或（M1 临时语义）当前平台不在 platform.native 中。
	StateIncompatible State = "incompatible"
)

// IncompatibleKind 区分 [StateIncompatible] 的两种原因。
type IncompatibleKind string

const (
	// IncompatibleNone：状态不是 incompatible。
	IncompatibleNone IncompatibleKind = ""
	// IncompatibleContract：清单声明的契约版本内核不满足（永久性的契约不兼容）。
	IncompatibleContract IncompatibleKind = "contract"
	// IncompatiblePlatform：当前平台不在 platform.native 中。这是 M1 的临时语义：M4 引入独立网关与 capability 后，
	// “非原生平台但 gateway=true”的插件将交由 capability 判定，不再归入 incompatible。
	IncompatiblePlatform IncompatibleKind = "platform"
)

// Status 是某一时刻的状态快照（值拷贝，调用方可随意持有）。
type Status struct {
	State State
	// Reason 是进入当前状态的原因（人类可读），off 状态可能为空。不含会话 Token。
	Reason string
	// Incompatible 仅在 State == StateIncompatible 时非空。
	Incompatible IncompatibleKind
	// AutoPaused 仅在 State == StatePaused 时有意义：true 表示连续失败达上限后自动暂停，false 表示用户暂停。
	AutoPaused bool
	// ConsecutiveFailures 是当前连续失败计数：每次瞬态启动失败或运行期异常 +1，
	// 持续 active 满稳定窗口或人工 Start 后清零；达到上限转 paused。
	ConsecutiveFailures int
	// Launches 是该 Supervisor 自创建以来拉起进程的总次数（含失败的尝试）。
	Launches int
	// InBackoff 为 true 表示正在等待退避定时器，BackoffDelay 是本次退避的时长。
	InBackoff    bool
	BackoffDelay time.Duration
	// PluginID 来自清单，清单尚未成功加载时为空。
	PluginID string
	// LauncherPID 是内核直接拉起的子进程 pid。Windows 上 venv 的 python.exe 是转发器，会再派生真实解释器，
	// 所以它可能不等于插件里 os.getpid() 的值，调用方与测试不得假设两者相同；无进程时为 0。
	LauncherPID int
}

var (
	// ErrAlreadyRunning 表示插件已在 starting / active，不能重复 Start。
	ErrAlreadyRunning = errors.New("supervisor: 插件已在运行")
	// ErrNotRunning 表示操作只对 starting / active 的插件有效。
	ErrNotRunning = errors.New("supervisor: 插件未在运行")
	// ErrNotStarted 是 Start 在没能进入 starting 时返回的错误的统称（failed / incompatible），
	// 具体原因见错误文本与 [Supervisor.Status]。
	ErrNotStarted = errors.New("supervisor: 插件未能启动")

	// ErrNoProvider 表示没有已启用的插件提供该契约（未安装、已停用、已暂停、启动失败或不兼容）。
	ErrNoProvider = errors.New("supervisor: 没有已启用的插件提供该契约")
	// ErrPluginUnavailable 表示插件已启用但此刻不能用（启动中、退避中、正在停用或重启），也用于已失效的旧连接。
	ErrPluginUnavailable = errors.New("supervisor: 插件当前不可用")
	// ErrAmbiguousProvider 表示多个已启用的插件声明了同一契约。
	ErrAmbiguousProvider = errors.New("supervisor: 多个插件提供同一契约")
	// ErrContractNotCallable 表示契约名为空或是生命周期契约，或者用业务连接调用了不属于该契约的方法。
	ErrContractNotCallable = errors.New("supervisor: 该契约不可调用")
)

// permanentError 标记不可恢复的错误：遇到它直接转 failed，不退避重试。
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// permanent 把 err 标记为永久错误。
func permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

func isPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

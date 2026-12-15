package gatewayclient

import "time"

// Clock 是 [PeerStore] 取时间的唯一来源（配对时间 paired_at_ns）。生产环境用 [SystemClock]，测试注入可手动推进的假时钟，
// 不靠 sleep。它与 audit.Clock 的方法集相同，所以同一个对象可以同时交给 audit.New 与 [NewPeerStore]。
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// SystemClock 是使用系统时间的 [Clock]，[NewPeerStore] 收到 nil 时钟时的默认值。
// 本包里只有 clock.go 这个文件允许直接读取系统时间（guard_test.go 整文件豁免，其余文件机械检查）。
var SystemClock Clock = systemClock{}

// Timer 是一个可停止的单次定时器：到期时在 C() 上收到一个时刻。它是 [Timers] 的返回类型。
type Timer interface {
	// C 返回到期通道。
	C() <-chan time.Time
	// Stop 停止定时器，返回它是否在到期前被成功停止。Stop 之后不得再依赖 C 上还会有值。
	Stop() bool
}

// Timers 是心跳节拍、心跳超时与重连退避取定时器的唯一来源。生产环境用 [SystemTimers]，测试注入与假时钟联动的假定时器，
// 不靠 sleep 与墙钟推进。它与 [Clock] 应来自同一个时间源（测试里是同一个假时钟对象）。
type Timers interface {
	NewTimer(d time.Duration) Timer
}

type systemTimers struct{}

type systemTimer struct{ t *time.Timer }

func (s systemTimer) C() <-chan time.Time { return s.t.C }
func (s systemTimer) Stop() bool          { return s.t.Stop() }

func (systemTimers) NewTimer(d time.Duration) Timer { return systemTimer{t: time.NewTimer(d)} }

// SystemTimers 是使用系统定时器的 [Timers]，[ManagerConfig.Timers] 为 nil 时的默认值。
// 与 [SystemClock] 一样，只有 clock.go 允许直接使用 time 的定时器。
var SystemTimers Timers = systemTimers{}

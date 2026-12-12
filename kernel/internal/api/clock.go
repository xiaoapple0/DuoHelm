package api

import "time"

// Clock 是本包取时间与定时的唯一来源（内核启动时刻、事件流心跳）。生产环境用 [SystemClock]，测试注入可手动推进的假时钟。
type Clock interface {
	Now() time.Time
	// NewTimer 返回一个在绝对时刻 at 到达时在 C 上送出当前时间的单次定时器；at 不晚于当前时间时立即到点。
	// 用绝对时刻而不是时长，使假时钟不需要猜测调用方“当时”的时间。
	NewTimer(at time.Time) Timer
}

// Timer 是 [Clock.NewTimer] 返回的单次定时器。
type Timer interface {
	// C 返回到点通知通道（容量至少为 1，到点后送出一个值）。
	C() <-chan time.Time
	// Stop 取消定时器，不再送出值；已到点或已停止返回 false。可重复调用。
	Stop() bool
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) NewTimer(at time.Time) Timer {
	return systemTimer{t: time.NewTimer(time.Until(at))}
}

type systemTimer struct{ t *time.Timer }

func (s systemTimer) C() <-chan time.Time { return s.t.C }
func (s systemTimer) Stop() bool          { return s.t.Stop() }

// SystemClock 是使用系统时间的 [Clock]，[Options.Clock] 为 nil 时的默认值。
// 本包里只有 clock.go 这个文件允许直接读取系统时间或创建定时器（guard_test.go 整文件豁免，其余文件机械检查）。
var SystemClock Clock = systemClock{}

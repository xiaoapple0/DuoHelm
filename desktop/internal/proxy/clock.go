package proxy

import "time"

// Clock 是本包取时间的唯一来源（恢复节流的最小间隔）。生产环境用 [SystemClock]，测试注入可手动推进的假时钟。
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// SystemClock 是使用系统时间的 [Clock]，[Options.Clock] 为 nil 时的默认值。
var SystemClock Clock = systemClock{}

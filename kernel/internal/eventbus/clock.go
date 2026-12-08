package eventbus

import "time"

// Clock 是总线取时间的唯一来源。生产环境用 [SystemClock]，测试注入可手动推进的假时钟，
// 不靠 sleep。实现必须不阻塞，且不得回调同一个 [Bus]（Publish 在持有总线锁时调用它）。
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// SystemClock 是使用系统时间的 [Clock]，[Options.Clock] 为空时的默认值。
// 本包里只有 clock.go 这个文件允许直接读取系统时间（guard_test.go 整文件豁免，其余文件机械检查）。
var SystemClock Clock = systemClock{}

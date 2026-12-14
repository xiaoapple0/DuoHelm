package gwcrypto

import "time"

// Clock 是本包取时间的唯一来源（证书有效期的签发与校验）。生产环境用 [SystemClock]，
// 测试注入可手动指定的假时钟；传 nil 等价于 [SystemClock]。
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// SystemClock 是使用系统时间的 [Clock]。
var SystemClock Clock = systemClock{}

// orSystem 把 nil 时钟换成 [SystemClock]。
func orSystem(c Clock) Clock {
	if c == nil {
		return SystemClock
	}
	return c
}

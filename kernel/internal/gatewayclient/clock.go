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

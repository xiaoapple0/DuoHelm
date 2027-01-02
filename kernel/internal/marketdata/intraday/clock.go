package intraday

import (
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// 本文件是包内取时间的唯一入口。scheduler.SystemClock 的时刻带单调时钟读数，两个这样的时刻只按单调时钟比较：
// 系统时间被改看不出来，部分系统上休眠的时长也不算在内。所以取到后立即用 Round(0) 去掉它，包内保存、比较、
// 相减的时刻都来自这里。guard_test.go 机械检查其他文件不直接取时间。

// beijing 是固定的 UTC+8，口径与 kline、barstore 一致。
var beijing = time.FixedZone("CST", 8*60*60)

const (
	jumpForward  = 10 * time.Second // 同一天内两次检查的墙上时间间隔超过它，视为休眠过或系统时间被改
	jumpBackward = time.Second      // 倒退超过它同样视为跳变
)

type wallClock struct{ c scheduler.Clock }

// now 返回不带单调时钟读数的当前时间。
func (w wallClock) now() time.Time { return w.c.Now().Round(0) }

// timer 返回的定时器只当作唤醒信号：通道送出的时间带单调读数，不使用它的值。
func (w wallClock) timer(at time.Time) scheduler.Timer { return w.c.NewTimer(at) }

// jumped 报告同一天内的两次检查之间墙上时间是否跳变。prev 与 cur 必须都来自 now。
func jumped(prev, cur time.Time) bool {
	d := cur.Sub(prev)
	return d > jumpForward || d < -jumpBackward
}

// dateOf 返回 t 对应的北京日期。
func dateOf(t time.Time) civil.Date { return civil.DateOf(t.In(beijing)) }

// timeOn 返回 d 当天距零点 offset 的北京时间。
func timeOn(d civil.Date, offset time.Duration) time.Time {
	return time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, beijing).Add(offset)
}

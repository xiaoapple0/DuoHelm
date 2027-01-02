package intraday

import (
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// 每日流程的时刻（北京时间，距当天零点）。
const (
	openAt   = 9 * time.Hour                // 开始订阅：首次订阅约 28 秒，失败还要重试，要赶在 09:25 集合竞价结果之前
	reportAt = 9*time.Hour + 25*time.Minute // 记一条订阅结果
	closeAt  = 15*time.Hour + 5*time.Minute // 收盘收尾，与 kline 一致
	giveUpAt = 15*time.Hour + 10*time.Minute
)

// 连续竞价时段。只在这两段内检查整条连接静默：午休与 14:57 起的收盘集合竞价可以长时间没有推送。
var sessions = [...]struct{ from, to time.Duration }{
	{9*time.Hour + 30*time.Minute, 11*time.Hour + 30*time.Minute},
	{13 * time.Hour, 14*time.Hour + 57*time.Minute},
}

// sessionStart 返回 now 所在连续竞价时段的开始时刻；不在时段内时 ok 为假。
func sessionStart(now time.Time) (start time.Time, ok bool) {
	d := dateOf(now)
	for _, s := range sessions {
		if from := timeOn(d, s.from); !now.Before(from) && now.Before(timeOn(d, s.to)) {
			return from, true
		}
	}
	return time.Time{}, false
}

// action 是“现在该做什么”。
type action int

const (
	actIdle     action = iota + 1 // 空闲：09:00 之前或非交易日
	actUnknown                    // 日历未知
	actStart                      // 建账本并运行
	actContinue                   // 当日账本继续
	actFinish                     // 收尾
	actClosed                     // 当日账本已定稿
	actLate                       // 补建一份已定稿的账本
	actRollover                   // 日期前进，先给前一天收尾
	actSuspend                    // 系统日期早于账本日期
)

// dayInput 是 [decide] 的输入。trading 与 calErr 是日历对 now 所在日期的答复；ledger 为零值表示没有账本。
type dayInput struct {
	now     time.Time
	trading bool
	calErr  error
	ledger  civil.Date
	final   bool
}

// decide 由当前时刻、日历结果、账本日期与是否定稿得出动作。当日已经有账本时不再看日历：开始后日历变化不中途停止。
func decide(in dayInput) action {
	today := dateOf(in.now)
	if in.ledger != (civil.Date{}) {
		switch c := today.Compare(in.ledger); {
		case c < 0:
			// 时间不可信。已定稿的账本同样不重开，也不被更早的日期替换。
			return actSuspend
		case c == 0 && in.final:
			return actClosed
		case c == 0 && !in.now.Before(timeOn(today, closeAt)):
			return actFinish
		case c == 0:
			return actContinue
		case !in.final:
			return actRollover
		}
	}
	switch {
	case in.calErr != nil:
		return actUnknown
	case !in.trading || in.now.Before(timeOn(today, openAt)):
		return actIdle
	case !in.now.Before(timeOn(today, closeAt)):
		return actLate
	}
	return actStart
}

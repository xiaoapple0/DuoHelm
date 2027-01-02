package scheduler

import (
	"errors"
	"fmt"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// WeekdayCalendar 是只供本包测试使用的日历：在 [From, To]（含两端）内周一至周五为交易日、周末不是，
// 范围外返回 ErrOutOfRange。它不含任何节假日，生产代码用 kernel/internal/marketdata/calendar。
//
// 它忽略 exchange（仅要求非空）。零值（或 From / To 不合法、To 早于 From）的范围不覆盖任何日期，
// 每次查询都返回包装了 ErrOutOfRange 的错误。
type WeekdayCalendar struct {
	From, To civil.Date
}

// NewWeekdayCalendar 校验范围后创建 WeekdayCalendar：from、to 必须是合法日期且 from 不晚于 to。
func NewWeekdayCalendar(from, to civil.Date) (WeekdayCalendar, error) {
	c := WeekdayCalendar{From: from, To: to}
	if err := c.checkRange(); err != nil {
		return WeekdayCalendar{}, err
	}
	return c, nil
}

func (c WeekdayCalendar) checkRange() error {
	if !c.From.IsValid() || !c.To.IsValid() || c.From.Compare(c.To) > 0 {
		return fmt.Errorf("%w: 日历范围 [%s, %s] 不合法", ErrOutOfRange, c.From, c.To)
	}
	return nil
}

// IsTradingDay 实现 Calendar。exchange 为空、date 不合法返回错误；范围外返回包装了 ErrOutOfRange 的错误。
func (c WeekdayCalendar) IsTradingDay(exchange string, date civil.Date) (bool, error) {
	if exchange == "" {
		return false, errors.New("scheduler: exchange 不得为空")
	}
	if !date.IsValid() {
		return false, fmt.Errorf("scheduler: 非法日期 %s", date)
	}
	if err := c.checkRange(); err != nil {
		return false, err
	}
	if date.Compare(c.From) < 0 || date.Compare(c.To) > 0 {
		return false, fmt.Errorf("%w: %s 不在 [%s, %s] 内", ErrOutOfRange, date, c.From, c.To)
	}
	wd := date.Weekday()
	return wd != time.Saturday && wd != time.Sunday, nil
}

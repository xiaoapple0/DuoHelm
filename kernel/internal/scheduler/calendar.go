package scheduler

import (
	"errors"
	"fmt"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// ErrOutOfRange 表示日历不覆盖所查日期。调用方可用 errors.Is 判断；返回它的日历必须被当作
// “日历不可用”处理（fail-closed），而不是“非交易日”。
var ErrOutOfRange = errors.New("scheduler: 日期超出日历覆盖范围")

// Calendar 判断某交易所在某个自然日（交易所时区的日期）是否是交易日。
// 返回错误（含 ErrOutOfRange）表示“未知”：绝不能解读为“是”或“否”。
type Calendar interface {
	IsTradingDay(exchange string, date civil.Date) (bool, error)
}

// WeekdayCalendar 是平台阶段的模拟日历：在 [From, To]（含两端）内周一至周五为交易日、周末不是，
// 范围外返回 ErrOutOfRange。
//
// **它不含任何节假日，不可用于真实交易。** 它忽略 exchange（仅要求非空）。
// 零值（或 From / To 不合法、To 早于 From）的范围不覆盖任何日期，每次查询都返回包装了 ErrOutOfRange 的错误。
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

// FixedCalendar 是测试用日历：键为交易所，值为该交易所的交易日集合（值为 true 才是交易日）。
// 交易所已列出时，集合之外的日期是“非交易日”（返回 false, nil，不是 ErrOutOfRange），所以稀疏的集合会让
// Next / Prev 的扫描触达 MaxScanDays；交易所没有列出则返回错误（未知不等于非交易日）。
type FixedCalendar map[string]map[civil.Date]bool

// IsTradingDay 实现 Calendar。
func (c FixedCalendar) IsTradingDay(exchange string, date civil.Date) (bool, error) {
	days, ok := c[exchange]
	if !ok {
		return false, fmt.Errorf("scheduler: FixedCalendar 未列出交易所 %q", exchange)
	}
	if !date.IsValid() {
		return false, fmt.Errorf("scheduler: 非法日期 %s", date)
	}
	return days[date], nil
}

package scheduler

import (
	"errors"
	"fmt"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// ErrOutOfRange 表示日历不覆盖所查日期。调用方可用 errors.Is 判断；返回它的日历必须被当作
// “日历不可用”处理（fail-closed），而不是“非交易日”。
var ErrOutOfRange = errors.New("scheduler: 日期超出日历覆盖范围")

// Calendar 判断某交易所在某个自然日（交易所时区的日期）是否是交易日。
// 返回错误（含 ErrOutOfRange）表示“未知”：绝不能解读为“是”或“否”。
//
// 实现必须并发安全，且不能阻塞：[Engine] 在持有自己的锁时、重启恢复阶段以及到点复查时都会调用它，
// 后两处不持锁，可能与 Reload 里的调用同时发生。
type Calendar interface {
	IsTradingDay(exchange string, date civil.Date) (bool, error)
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

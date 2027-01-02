package calendar

import (
	"fmt"
	"slices"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// 一个完整年份里周一至周五的休市天数必须落在这个区间，用来识破“整年填 0”或“只按周末填充”的占位数据。
const (
	minWeekdayClosed = 5
	maxWeekdayClosed = 40
)

func newYear(year int) civil.Date { return civil.Date{Year: year, Month: time.January, Day: 1} }
func yearEnd(year int) civil.Date { return civil.Date{Year: year, Month: time.December, Day: 31} }

// validate 检查来源返回的内容。start、end 是请求范围（end 是明年的 12 月 31 日），today 是本次取数开始时的北京日期。
//
// 返回错误表示整份拒绝。否则 accepted 是可以保存的部分（非空、连续）；dropped 非空说明明年整段被丢弃及其原因。
func validate(resp []*historyv1.CalendarDay, start, end, today civil.Date) (accepted []day, dropped string, err error) {
	// 第一步：整份格式。任何一处不满足，返回内容就不可信。
	days := make([]day, 0, len(resp))
	for _, r := range resp {
		d, err := parseDate(r.GetDate())
		if err != nil {
			return nil, "", fmt.Errorf("calendar: 来源返回了%w", err)
		}
		if d.Compare(start) < 0 || d.Compare(end) > 0 {
			return nil, "", fmt.Errorf("calendar: 来源返回了请求范围 [%s, %s] 之外的日期 %s", start, end, d)
		}
		if n := len(days); n > 0 && d.Compare(days[n-1].date) <= 0 {
			return nil, "", fmt.Errorf("calendar: 来源返回的日期重复或乱序（%s 之后是 %s）", days[n-1].date, d)
		}
		days = append(days, day{date: d, trading: r.GetIsTradingDay()})
	}

	// 第二步：按年份分两段。
	split := slices.IndexFunc(days, func(d day) bool { return d.date.Year > today.Year })
	if split < 0 {
		split = len(days)
	}
	current, next := days[:split], days[split:]

	// 今年及以前：从请求的开始日起逐日连续且包含今天。
	if len(current) == 0 || current[0].date != start {
		return nil, "", fmt.Errorf("calendar: 来源返回的日历没有从 %s 开始", start)
	}
	for i := 1; i < len(current); i++ {
		if want := current[i-1].date.AddDays(1); current[i].date != want {
			return nil, "", fmt.Errorf("calendar: 来源返回的日历缺 %s", want)
		}
	}
	last := current[len(current)-1].date
	if last.Compare(today) < 0 {
		return nil, "", fmt.Errorf("calendar: 来源返回的日历只到 %s，不含今天 %s", last, today)
	}
	if err := checkContent(current); err != nil {
		return nil, "", fmt.Errorf("calendar: %w", err)
	}

	// 明年：要么整年可用，要么整年丢弃。没有返回属于还没公布。
	if len(next) == 0 {
		return current, "", nil
	}
	first, final := newYear(today.Year+1), yearEnd(today.Year+1)
	// 日期已严格递增且都在范围内：首尾与个数都对上即一天不缺。
	daysInNext := time.Date(final.Year, final.Month, final.Day, 0, 0, 0, 0, time.UTC).YearDay()
	switch {
	case last != yearEnd(today.Year):
		return current, fmt.Sprintf("今年的数据只到 %s，保存明年会断档", last), nil
	case len(next) != daysInNext || next[0].date != first || next[len(next)-1].date != final:
		return current, fmt.Sprintf("%d 年的数据不完整", first.Year), nil
	}
	if err := checkContent(next); err != nil {
		return current, err.Error(), nil
	}
	return days, "", nil
}

// checkContent 检查一段连续的日历：周末不能是交易日；段内每个完整年份的工作日休市天数在合理区间。
func checkContent(days []day) error {
	closed := 0
	complete := false // 当前年份是否从 1 月 1 日开始
	for _, d := range days {
		weekend := d.date.Weekday() == time.Saturday || d.date.Weekday() == time.Sunday
		if weekend && d.trading {
			return fmt.Errorf("周末 %s 被标为交易日", d.date)
		}
		if d.date == newYear(d.date.Year) {
			closed, complete = 0, true
		}
		if !weekend && !d.trading {
			closed++
		}
		if complete && d.date == yearEnd(d.date.Year) && (closed < minWeekdayClosed || closed > maxWeekdayClosed) {
			return fmt.Errorf("%d 年周一至周五休市 %d 天，不在 %d 到 %d 之间", d.date.Year, closed, minWeekdayClosed, maxWeekdayClosed)
		}
	}
	return nil
}

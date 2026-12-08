package scheduler

import (
	"errors"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

func date(y int, m time.Month, d int) civil.Date { return civil.Date{Year: y, Month: m, Day: d} }

func TestWeekdayCalendar(t *testing.T) {
	testsandbox.New(t)
	// 2026-12-04 周五 … 2026-12-14 周一（含两端）。
	cal, err := NewWeekdayCalendar(date(2026, 12, 4), date(2026, 12, 14))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		d     civil.Date
		want  bool
		oor   bool // 期望 ErrOutOfRange
		isErr bool
	}{
		{"起点 周五 含", date(2026, 12, 4), true, false, false},
		{"周六", date(2026, 12, 5), false, false, false},
		{"周日", date(2026, 12, 6), false, false, false},
		{"周一", date(2026, 12, 7), true, false, false},
		{"终点 周一 含", date(2026, 12, 14), true, false, false},
		{"起点前一天", date(2026, 12, 3), false, true, true},
		{"终点后一天", date(2026, 12, 15), false, true, true},
		{"非法日期 2 月 30 日", date(2026, 2, 30), false, false, true},
	}
	for _, c := range cases {
		got, err := cal.IsTradingDay("XSHG", c.d)
		if got != c.want || (err != nil) != c.isErr || errors.Is(err, ErrOutOfRange) != c.oor {
			t.Errorf("%s: IsTradingDay(%v) = %v, %v；期望 %v，err=%v，outOfRange=%v", c.name, c.d, got, err, c.want, c.isErr, c.oor)
		}
	}
	if _, err := cal.IsTradingDay("", date(2026, 12, 7)); err == nil {
		t.Error("空 exchange 应报错")
	}
}

func TestWeekdayCalendarInvalidRangeCoversNothing(t *testing.T) {
	testsandbox.New(t)
	for name, cal := range map[string]WeekdayCalendar{
		"零值":       {},
		"From晚于To": {From: date(2026, 12, 8), To: date(2026, 12, 7)},
		"From非法":   {From: date(2026, 2, 30), To: date(2026, 12, 7)},
		"To非法":     {From: date(2026, 1, 1), To: date(2026, 13, 1)},
	} {
		got, err := cal.IsTradingDay("XSHG", date(2026, 12, 7))
		if got || !errors.Is(err, ErrOutOfRange) {
			t.Errorf("%s: = %v, %v；期望 false 与 ErrOutOfRange", name, got, err)
		}
	}
	if _, err := NewWeekdayCalendar(date(2026, 12, 8), date(2026, 12, 7)); !errors.Is(err, ErrOutOfRange) {
		t.Errorf("From 晚于 To 应被构造函数拒绝，得到 %v", err)
	}
	if _, err := NewWeekdayCalendar(date(2026, 2, 30), date(2026, 12, 7)); err == nil {
		t.Error("非法 From 应被构造函数拒绝")
	}
	if _, err := NewWeekdayCalendar(date(2026, 12, 7), date(2026, 12, 7)); err != nil {
		t.Errorf("From 等于 To 是合法的单日范围: %v", err)
	}
}

func TestFixedCalendar(t *testing.T) {
	testsandbox.New(t)
	cal := FixedCalendar{
		"XSHG": {date(2026, 12, 7): true, date(2026, 12, 8): false},
		"EMPT": {},
	}
	for _, c := range []struct {
		ex   string
		d    civil.Date
		want bool
	}{
		{"XSHG", date(2026, 12, 7), true},
		{"XSHG", date(2026, 12, 8), false}, // 显式 false
		{"XSHG", date(2026, 12, 9), false}, // 集合外 = 非交易日（不是 ErrOutOfRange）
		{"XSHG", date(2030, 1, 1), false},  // 远处也一样
		{"EMPT", date(2026, 12, 7), false}, // 已列出但为空
	} {
		got, err := cal.IsTradingDay(c.ex, c.d)
		if err != nil || got != c.want {
			t.Errorf("IsTradingDay(%s, %v) = %v, %v；期望 %v, nil", c.ex, c.d, got, err, c.want)
		}
	}
	if got, err := cal.IsTradingDay("XSHE", date(2026, 12, 7)); got || err == nil {
		t.Errorf("未列出的交易所应报错（未知不等于非交易日），得到 %v, %v", got, err)
	}
	if got, err := cal.IsTradingDay("XSHG", date(2026, 2, 30)); got || err == nil {
		t.Errorf("非法日期应报错，得到 %v, %v", got, err)
	}
}

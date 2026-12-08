package scheduler

import (
	"errors"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// 2026-12-04 周五，12-05 周六，12-06 周日，12-07 周一。

func weekdayCal(t *testing.T, from, to civil.Date) WeekdayCalendar {
	t.Helper()
	c, err := NewWeekdayCalendar(from, to)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNextPrevTradingDayAcrossWeekend(t *testing.T) {
	testsandbox.New(t)
	l := shanghai(t)
	cal := weekdayCal(t, date(2026, 12, 1), date(2026, 12, 31))
	task := tradingTask("XSHG", tod(9, 30, 0))
	at := func(d, h, m, s, ns int) time.Time { return time.Date(2026, 12, d, h, m, s, ns, l) }

	nextCases := []struct {
		name  string
		after time.Time
		want  time.Time
	}{
		{"当日触发前", at(4, 9, 0, 0, 0), at(4, 9, 30, 0, 0)},
		{"差 1ns 到点", at(4, 9, 29, 59, 999999999), at(4, 9, 30, 0, 0)},
		{"恰在触发时刻：严格晚于，所以跳到下一个交易日（跨周末）", at(4, 9, 30, 0, 0), at(7, 9, 30, 0, 0)},
		{"过了触发时刻 1ns", at(4, 9, 30, 0, 1), at(7, 9, 30, 0, 0)},
		{"周六", at(5, 12, 0, 0, 0), at(7, 9, 30, 0, 0)},
		{"周日", at(6, 12, 0, 0, 0), at(7, 9, 30, 0, 0)},
		{"周一到点前", at(7, 9, 0, 0, 0), at(7, 9, 30, 0, 0)},
		{"UTC 输入：2026-12-06T17:00Z 是周一 01:00（上海）", time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC), at(7, 9, 30, 0, 0)},
	}
	for _, c := range nextCases {
		got, err := Next(cal, task, c.after)
		if err != nil || got.CalendarErr != nil || !got.At.Equal(c.want) || got.At.Location() != l {
			t.Errorf("Next %s: = %v（%v）, %v；期望 %v（上海时区）", c.name, got.At, got.CalendarErr, err, c.want)
		}
	}

	prevCases := []struct {
		name     string
		notAfter time.Time
		want     time.Time
	}{
		{"恰在触发时刻：不晚于，所以就是当日", at(4, 9, 30, 0, 0), at(4, 9, 30, 0, 0)},
		{"差 1ns 未到点：回到上一个交易日（周四）", at(4, 9, 29, 59, 999999999), at(3, 9, 30, 0, 0)},
		{"周一到点前：回到周五（跨周末）", at(7, 9, 0, 0, 0), at(4, 9, 30, 0, 0)},
		{"周日", at(6, 12, 0, 0, 0), at(4, 9, 30, 0, 0)},
		{"周六", at(5, 12, 0, 0, 0), at(4, 9, 30, 0, 0)},
		{"周一过了触发时刻", at(7, 9, 30, 0, 1), at(7, 9, 30, 0, 0)},
	}
	for _, c := range prevCases {
		got, err := Prev(cal, task, c.notAfter)
		if err != nil || got.CalendarErr != nil || !got.At.Equal(c.want) || got.At.Location() != l {
			t.Errorf("Prev %s: = %v（%v）, %v；期望 %v（上海时区）", c.name, got.At, got.CalendarErr, err, c.want)
		}
	}
}

// 自然日按上海时区计：触发时刻 00:30 的任务，UTC 时间仍是前一天；错误地用 UTC 日期会把 Prev 回退到周五。
func TestPrevUsesShanghaiCalendarDay(t *testing.T) {
	testsandbox.New(t)
	l := shanghai(t)
	cal := weekdayCal(t, date(2026, 12, 1), date(2026, 12, 31))
	task := tradingTask("XSHG", tod(0, 30, 0))
	// 2026-12-06T17:00Z = 周一 2026-12-07 01:00（上海）。
	got, err := Prev(cal, task, time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC))
	want := time.Date(2026, 12, 7, 0, 30, 0, 0, l)
	if err != nil || got.CalendarErr != nil || !got.At.Equal(want) {
		t.Fatalf("Prev = %v（%v）, %v；期望 %v", got.At, got.CalendarErr, err, want)
	}
	// 对称：Next 从 UTC 周日 16:00（上海周一 00:00）出发，当日 00:30 就是下一次。
	got, err = Next(cal, task, time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC))
	if err != nil || got.CalendarErr != nil || !got.At.Equal(want) {
		t.Fatalf("Next = %v（%v）, %v；期望 %v", got.At, got.CalendarErr, err, want)
	}
}

func TestCalendarRangeBoundaries(t *testing.T) {
	testsandbox.New(t)
	l := shanghai(t)
	task := tradingTask("XSHG", tod(9, 30, 0))
	at := func(d int, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, l) }

	t.Run("范围终点是周五（含）：之后的自然日带 CalendarErr，不跳到下周一也不报错", func(t *testing.T) {
		testsandbox.New(t)
		cal := weekdayCal(t, date(2026, 12, 1), date(2026, 12, 4))
		got, err := Next(cal, task, at(3, 10, 0))
		if err != nil || got.CalendarErr != nil || !got.At.Equal(at(4, 9, 30)) {
			t.Fatalf("终点当日: = %v（%v）, %v", got.At, got.CalendarErr, err)
		}
		// 终点之后每个自然日（含周末）都返回该日的 At 与 ErrOutOfRange，直到调用方自行停止。
		after := at(4, 9, 30)
		for _, day := range []int{5, 6, 7, 8} {
			got, err = Next(cal, task, after)
			if err != nil || !errors.Is(got.CalendarErr, ErrOutOfRange) || !got.At.Equal(at(day, 9, 30)) {
				t.Fatalf("12-%02d: = %v（%v）, %v；期望该日 At 与 ErrOutOfRange", day, got.At, got.CalendarErr, err)
			}
			after = got.At
		}
	})

	t.Run("范围起点是周一（含）：Prev 越过起点得到前一自然日（周日）与 ErrOutOfRange", func(t *testing.T) {
		testsandbox.New(t)
		cal := weekdayCal(t, date(2026, 12, 7), date(2026, 12, 11))
		got, err := Prev(cal, task, at(7, 9, 30))
		if err != nil || got.CalendarErr != nil || !got.At.Equal(at(7, 9, 30)) {
			t.Fatalf("起点当日: = %v（%v）, %v", got.At, got.CalendarErr, err)
		}
		got, err = Prev(cal, task, at(7, 9, 0))
		if err != nil || !errors.Is(got.CalendarErr, ErrOutOfRange) || !got.At.Equal(at(6, 9, 30)) {
			t.Fatalf("起点前: = %v（%v）, %v；期望 12-06 09:30 与 ErrOutOfRange", got.At, got.CalendarErr, err)
		}
	})

	t.Run("范围内的周末被跳过，范围外的第一天才返回错误", func(t *testing.T) {
		testsandbox.New(t)
		cal := weekdayCal(t, date(2026, 12, 1), date(2026, 12, 6)) // 终点是周日
		got, err := Next(cal, task, at(4, 9, 30))
		if err != nil || !errors.Is(got.CalendarErr, ErrOutOfRange) || !got.At.Equal(at(7, 9, 30)) {
			t.Fatalf("= %v（%v）, %v；期望 12-07 09:30 与 ErrOutOfRange", got.At, got.CalendarErr, err)
		}
	})

	t.Run("零值日历：每个自然日都是 ErrOutOfRange", func(t *testing.T) {
		testsandbox.New(t)
		got, err := Next(WeekdayCalendar{}, task, at(4, 10, 0))
		if err != nil || !errors.Is(got.CalendarErr, ErrOutOfRange) || !got.At.Equal(at(5, 9, 30)) {
			t.Fatalf("= %v（%v）, %v", got.At, got.CalendarErr, err)
		}
	})
}

type errCalendar struct{ err error }

func (c errCalendar) IsTradingDay(string, civil.Date) (bool, error) { return false, c.err }

func TestCalendarErrorOtherThanOutOfRangeIsAlsoReturnedNotSkipped(t *testing.T) {
	testsandbox.New(t)
	l := shanghai(t)
	boom := errors.New("日历数据损坏")
	got, err := Next(errCalendar{boom}, tradingTask("XSHG", tod(9, 30, 0)), time.Date(2026, 12, 4, 10, 0, 0, 0, l))
	if err != nil || !errors.Is(got.CalendarErr, boom) || errors.Is(got.CalendarErr, ErrOutOfRange) {
		t.Fatalf("= %v（%v）, %v", got.At, got.CalendarErr, err)
	}
	if want := time.Date(2026, 12, 5, 9, 30, 0, 0, l); !got.At.Equal(want) {
		t.Errorf("At = %v，期望 %v（不跳过任何一天）", got.At, want)
	}
	got, err = Prev(errCalendar{boom}, tradingTask("XSHG", tod(9, 30, 0)), time.Date(2026, 12, 4, 10, 0, 0, 0, l))
	if err != nil || !errors.Is(got.CalendarErr, boom) || !got.At.Equal(time.Date(2026, 12, 4, 9, 30, 0, 0, l)) {
		t.Fatalf("Prev = %v（%v）, %v", got.At, got.CalendarErr, err)
	}
}

func TestScanLimit(t *testing.T) {
	testsandbox.New(t)
	l := shanghai(t)
	task := tradingTask("XSHG", tod(9, 30, 0))
	ref := time.Date(2026, 12, 1, 10, 0, 0, 0, l) // 当日 09:30 已过

	// Next：ref 当日不合格、不计数；第一个被检查的日子是 12-02，第 MaxScanDays 个是 12-02 + (MaxScanDays-1) 天。
	last := date(2026, 12, 2).AddDays(MaxScanDays - 1)
	for _, c := range []struct {
		name    string
		trading civil.Date
		wantErr bool
	}{
		{"第 MaxScanDays 个被检查的日子是交易日：找到", last, false},
		{"第 MaxScanDays+1 个：超过上限", last.AddDays(1), true},
	} {
		cal := FixedCalendar{"XSHG": {c.trading: true}}
		got, err := Next(cal, task, ref)
		if c.wantErr {
			if !errors.Is(err, ErrScanLimit) || errors.Is(err, ErrNoOccurrence) || got != (Occurrence{}) {
				t.Errorf("Next %s: = %v, %v；期望 ErrScanLimit", c.name, got, err)
			}
			continue
		}
		want := time.Date(c.trading.Year, c.trading.Month, c.trading.Day, 9, 30, 0, 0, l)
		if err != nil || got.CalendarErr != nil || !got.At.Equal(want) {
			t.Errorf("Next %s: = %v, %v；期望 %v", c.name, got, err, want)
		}
	}

	// Prev：ref 当日 09:30 ≤ ref，是第一个被检查的日子（12-01）。
	first := date(2026, 12, 1).AddDays(-(MaxScanDays - 1))
	for _, c := range []struct {
		name    string
		trading civil.Date
		wantErr bool
	}{
		{"Prev 第 MaxScanDays 个：找到", first, false},
		{"Prev 第 MaxScanDays+1 个：超过上限", first.AddDays(-1), true},
	} {
		cal := FixedCalendar{"XSHG": {c.trading: true}}
		got, err := Prev(cal, task, ref)
		if c.wantErr {
			if !errors.Is(err, ErrScanLimit) || got != (Occurrence{}) {
				t.Errorf("%s: = %v, %v；期望 ErrScanLimit", c.name, got, err)
			}
			continue
		}
		want := time.Date(c.trading.Year, c.trading.Month, c.trading.Day, 9, 30, 0, 0, l)
		if err != nil || !got.At.Equal(want) {
			t.Errorf("%s: = %v, %v；期望 %v", c.name, got, err, want)
		}
	}

	// 已列出但没有任何交易日的交易所：触达上限而不是无限循环。
	if _, err := Next(FixedCalendar{"XSHG": {}}, task, ref); !errors.Is(err, ErrScanLimit) {
		t.Errorf("空集合: %v，期望 ErrScanLimit", err)
	}
	if _, err := Prev(FixedCalendar{"XSHG": {}}, task, ref); !errors.Is(err, ErrScanLimit) {
		t.Errorf("Prev 空集合: %v，期望 ErrScanLimit", err)
	}
	// 日历按交易所取值：Task 的交易所没有列出时是日历错误（带 CalendarErr 返回），不是“非交易日”。
	got, err := Next(FixedCalendar{"XSHE": {date(2026, 12, 7): true}}, task, ref)
	if err != nil || got.CalendarErr == nil {
		t.Errorf("未列出的交易所: = %v, %v；期望带 CalendarErr", got, err)
	}
}

// 记录被调用次数、以便断言 Once 不查询日历的日历。
type spyCalendar struct{ calls int }

func (c *spyCalendar) IsTradingDay(string, civil.Date) (bool, error) {
	c.calls++
	return false, errors.New("不应被调用")
}

func TestOnceNextPrevDoesNotQueryCalendar(t *testing.T) {
	testsandbox.New(t)
	l := shanghai(t)
	// 周六 10:00（上海），以 UTC 给出：2026-12-05T02:00Z。周末也会触发，因为 Once 不看日历。
	onceAt := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	task := onceTask(onceAt)
	spy := &spyCalendar{}
	for _, cal := range []Calendar{spy, nil} {
		cases := []struct {
			name string
			f    func() (Occurrence, error)
			want error // nil 表示应返回 onceAt
		}{
			{"Next 早于 At", func() (Occurrence, error) { return Next(cal, task, onceAt.Add(-time.Nanosecond)) }, nil},
			{"Next 等于 At：严格晚于，无更多触发", func() (Occurrence, error) { return Next(cal, task, onceAt) }, ErrNoOccurrence},
			{"Next 晚于 At", func() (Occurrence, error) { return Next(cal, task, onceAt.Add(time.Hour)) }, ErrNoOccurrence},
			{"Prev 等于 At：不晚于，返回 At", func() (Occurrence, error) { return Prev(cal, task, onceAt) }, nil},
			{"Prev 晚于 At", func() (Occurrence, error) { return Prev(cal, task, onceAt.Add(time.Hour)) }, nil},
			{"Prev 早于 At 1ns：无", func() (Occurrence, error) { return Prev(cal, task, onceAt.Add(-time.Nanosecond)) }, ErrNoOccurrence},
		}
		for _, c := range cases {
			got, err := c.f()
			if c.want != nil {
				if !errors.Is(err, c.want) || got != (Occurrence{}) {
					t.Errorf("%s: = %v, %v；期望 %v", c.name, got, err, c.want)
				}
				continue
			}
			if err != nil || got.CalendarErr != nil || !got.At.Equal(onceAt) || got.At.Location() != l {
				t.Errorf("%s: = %v（%v）, %v；期望 %v（上海时区）", c.name, got.At, got.CalendarErr, err, onceAt)
			}
		}
	}
	if spy.calls != 0 {
		t.Errorf("Once 不应查询日历，却被调用 %d 次", spy.calls)
	}
}

func TestNextPrevRejectInvalidInputs(t *testing.T) {
	testsandbox.New(t)
	cal := weekdayCal(t, date(2026, 12, 1), date(2026, 12, 31))
	ref := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	var nilTrading *TradingDayAt
	cases := map[string]struct {
		cal Calendar
		tr  Trigger
	}{
		"nil 触发器":          {cal, nil},
		"指针触发器":            {cal, &TradingDayAt{Exchange: "XSHG", At: tod(9, 30, 0)}},
		"typed nil 指针触发器":  {cal, nilTrading},
		"非法时刻 24:00":       {cal, TradingDayAt{Exchange: "XSHG", At: tod(24, 0, 0)}},
		"空 exchange":       {cal, TradingDayAt{At: tod(9, 30, 0)}},
		"零值 Once":          {cal, Once{}},
		"TradingDayAt 无日历": {nil, TradingDayAt{Exchange: "XSHG", At: tod(9, 30, 0)}},
	}
	for name, c := range cases {
		task := Task{Trigger: c.tr}
		if got, err := Next(c.cal, task, ref); err == nil || errors.Is(err, ErrNoOccurrence) || errors.Is(err, ErrScanLimit) || got != (Occurrence{}) {
			t.Errorf("Next %s: = %v, %v；期望一般错误", name, got, err)
		}
		if got, err := Prev(c.cal, task, ref); err == nil || errors.Is(err, ErrNoOccurrence) || errors.Is(err, ErrScanLimit) || got != (Occurrence{}) {
			t.Errorf("Prev %s: = %v, %v；期望一般错误", name, got, err)
		}
	}
}

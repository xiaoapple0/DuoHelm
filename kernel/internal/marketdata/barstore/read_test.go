package barstore_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// series 是 sh 在 3 月 2 日至 5 日的四种数据（升序），每天两根分钟线取当天首尾分钟；另写入 sz 作干扰。
type series struct {
	minutes, fives, days []marketdata.Bar
	factors              []marketdata.AdjustFactor
}

func writeSeries(t *testing.T, e *env) series {
	t.Helper()
	var s series
	var noise []marketdata.Bar
	for d := 2; d <= 5; d++ {
		p := marketdata.Price(d * 1_000)
		s.minutes = append(s.minutes, minute(sh, at(d, 0, 0), p), minute(sh, at(d, 23, 59), p+1))
		s.fives = append(s.fives, fiveMin(sh, at(d, 0, 0), p+2), fiveMin(sh, at(d, 23, 55), p+3))
		s.days = append(s.days, daily(sh, day(d), p+4))
		s.factors = append(s.factors, factor(sh, day(d), int64(p)))
		noise = append(noise, minute(sz, at(d, 9, 30), p))
		must(t, e.PutHistoryBars(ctx, []marketdata.Bar{fiveMin(sz, at(d, 9, 30), p), daily(sz, day(d), p)}))
		must(t, e.PutAdjustFactors(ctx, []marketdata.AdjustFactor{factor(sz, day(d), 7)}))
	}
	// 写入顺序打乱。
	must(t, e.PutMinuteBars(ctx, barstore.StatusComputed, append(shuffled(s.minutes), noise...)))
	must(t, e.PutHistoryBars(ctx, shuffled(append(append([]marketdata.Bar{}, s.fives...), s.days...))))
	must(t, e.PutAdjustFactors(ctx, shuffled(s.factors)))
	return s
}

// shuffled 返回一个固定打乱顺序的副本：先倒序取偶数位，再倒序取奇数位。
func shuffled[T any](in []T) []T {
	var out []T
	for _, parity := range []int{0, 1} {
		for i := len(in) - 1; i >= 0; i-- {
			if i%2 == parity {
				out = append(out, in[i])
			}
		}
	}
	return out
}

// check 核对四种查询：perDay 为 2 的是分钟级数据，下标区间 [lo, hi) 以“天”为单位时乘以 2。
func (s series) check(t *testing.T, e *env, r barstore.Range, minuteLo, minuteHi, dayLo, dayHi int) {
	t.Helper()
	same(t, "1 分钟线", e.minutes(t, r), marked(barstore.StatusComputed, s.minutes[minuteLo:minuteHi]...))
	same(t, "5 分钟线", e.history(t, marketdata.Interval5Min, r), s.fives[minuteLo:minuteHi])
	same(t, "日线", e.history(t, marketdata.IntervalDay, r), s.days[dayLo:dayHi])
	same(t, "复权因子", e.factors(t, r), s.factors[dayLo:dayHi])
}

func TestQueryDateRange(t *testing.T) {
	e := newEnv(t)
	s := writeSeries(t, e)
	// 两端都包含：3、4 两天，首尾分钟都在，相邻日期不混入。
	s.check(t, e, barstore.Range{Symbol: sh, From: day(3), To: day(4)}, 2, 6, 1, 3)
	s.check(t, e, barstore.Range{Symbol: sh, From: day(3), To: day(3)}, 2, 4, 1, 2)
	s.check(t, e, all(sh), 0, 8, 0, 4)
}

func TestQueryLast(t *testing.T) {
	e := newEnv(t)
	s := writeSeries(t, e)
	// 两侧不限，跨日。
	s.check(t, e, barstore.Range{Symbol: sh, Last: 3}, 5, 8, 1, 4)
	// 数量不足。
	s.check(t, e, barstore.Range{Symbol: sh, Last: 100}, 0, 8, 0, 4)
	// 只限一侧。
	s.check(t, e, barstore.Range{Symbol: sh, To: day(3), Last: 3}, 1, 4, 0, 2)
	s.check(t, e, barstore.Range{Symbol: sh, From: day(5), Last: 3}, 6, 8, 3, 4)
	// 与日期范围同时使用：范围内最近的若干条。
	s.check(t, e, barstore.Range{Symbol: sh, From: day(2), To: day(4), Last: 3}, 3, 6, 0, 3)
	s.check(t, e, barstore.Range{Symbol: sh, From: day(4), To: day(4), Last: 5}, 4, 6, 2, 3)
}

func TestAdjustFactorAtOrBeforeDate(t *testing.T) {
	e := newEnv(t)
	first, second := factor(sh, day(3), 100_000_000), factor(sh, day(10), 120_000_000)
	must(t, e.PutAdjustFactors(ctx, []marketdata.AdjustFactor{second, first}))
	for to, want := range map[int][]marketdata.AdjustFactor{
		2:  {},
		3:  {first},
		9:  {first},
		10: {second},
		11: {second},
	} {
		same(t, "起点 "+day(to).String(), e.factors(t, barstore.Range{Symbol: sh, To: day(to), Last: 1}), want)
	}
}

func TestQueryValidationAndEmpty(t *testing.T) {
	e := newEnv(t)
	queries := map[string]func(barstore.Range) (int, error){
		"1 分钟": func(r barstore.Range) (int, error) {
			got, err := e.MinuteBars(ctx, r)
			return emptiness(got, err), err
		},
		"5 分钟": func(r barstore.Range) (int, error) {
			got, err := e.HistoryBars(ctx, marketdata.Interval5Min, r)
			return emptiness(got, err), err
		},
		"日线": func(r barstore.Range) (int, error) {
			got, err := e.HistoryBars(ctx, marketdata.IntervalDay, r)
			return emptiness(got, err), err
		},
		"复权因子": func(r barstore.Range) (int, error) {
			got, err := e.AdjustFactors(ctx, r)
			return emptiness(got, err), err
		},
	}
	invalidDate := civil.Date{Year: 2026, Month: 2, Day: 30}
	for name, query := range queries {
		for what, r := range map[string]barstore.Range{
			"无效的证券代码": {From: day(1), To: day(2)},
			"起始日期不合法": {Symbol: sh, From: invalidDate, To: day(2)},
			"结束日期不合法": {Symbol: sh, From: day(1), To: invalidDate},
			"起始晚于结束":  {Symbol: sh, From: day(3), To: day(2)},
			"Last 为负": {Symbol: sh, From: day(1), To: day(2), Last: -1},
			"缺起始日期":   {Symbol: sh, To: day(2)},
			"缺结束日期":   {Symbol: sh, From: day(2)},
			"全部不限":    {Symbol: sh},
		} {
			if _, err := query(r); !errors.Is(err, barstore.ErrInvalid) {
				t.Errorf("%s %s: err = %v，期望 ErrInvalid", name, what, err)
			}
		}
		// 没有数据：空切片（不是 nil）且无错误。
		for _, r := range []barstore.Range{all(sh), {Symbol: sh, Last: 1}} {
			if n, err := query(r); err != nil || n != 0 {
				t.Errorf("%s 空结果: n = %d, err = %v", name, n, err)
			}
		}
	}

	// 超出 Unix 纳秒范围的日期：分钟级查询不能溢出后查成空结果。
	early := civil.Date{Year: 1600, Month: 1, Day: 1}
	late := civil.Date{Year: 2300, Month: 1, Day: 1}
	last := civil.Date{Year: 9999, Month: 12, Day: 31}
	for _, name := range []string{"1 分钟", "5 分钟"} {
		for _, r := range []barstore.Range{
			{Symbol: sh, From: early, To: day(2)},
			{Symbol: sh, From: day(1), To: late},
			{Symbol: sh, From: late, Last: 1},
			{Symbol: sh, To: early, Last: 1},
			{Symbol: sh, To: last, Last: 1},
		} {
			if _, err := queries[name](r); !errors.Is(err, barstore.ErrInvalid) {
				t.Errorf("%s %s..%s: err = %v，期望 ErrInvalid", name, r.From, r.To, err)
			}
		}
	}

	for _, iv := range []marketdata.Interval{0, marketdata.Interval1Min, marketdata.Interval15Min, marketdata.Interval30Min, marketdata.Interval60Min, 99} {
		got, err := e.HistoryBars(ctx, iv, all(sh))
		if !errors.Is(err, barstore.ErrInvalid) || got != nil {
			t.Errorf("周期 %d: got = %v, err = %v，期望 ErrInvalid", iv, got, err)
		}
	}
}

// emptiness 在出错时返回 -1；成功但返回 nil 切片时返回 -2，把它与“空切片”区分开。
func emptiness[T any](got []T, err error) int {
	switch {
	case err != nil:
		return -1
	case got == nil:
		return -2
	}
	return len(got)
}

func TestHistoryAndMinuteAreSeparate(t *testing.T) {
	e := newEnv(t)
	one := minute(sh, at(2, 9, 30), 1_000)
	must(t, e.PutMinuteBars(ctx, barstore.StatusCorrected, []marketdata.Bar{one}))
	same(t, "只有 1 分钟线时查 5 分钟", e.history(t, marketdata.Interval5Min, all(sh)), []marketdata.Bar{})

	five := fiveMin(sh, at(2, 9, 30), 2_000)
	must(t, e.PutHistoryBars(ctx, []marketdata.Bar{five}))
	same(t, "1 分钟线不受影响", e.minutes(t, all(sh)), marked(barstore.StatusCorrected, one))
	same(t, "5 分钟线", e.history(t, marketdata.Interval5Min, all(sh)), []marketdata.Bar{five})
}

func TestQueryRejectsCorruptRows(t *testing.T) {
	const insert1m = `INSERT INTO bar_1m (symbol, start_ns, status, open_e4, high_e4, low_e4, close_e4, volume) VALUES ('600000.SH', ?, 1, 100, ?, 100, 100, 0)`
	const insert5m = `INSERT INTO bar_5m_history (symbol, start_ns, open_e4, high_e4, low_e4, close_e4, volume) VALUES ('600000.SH', ?, 100, ?, 100, 100, 0)`
	const insert1d = `INSERT INTO bar_1d (symbol, trade_date, open_e4, high_e4, low_e4, close_e4, volume) VALUES ('600000.SH', ?, 100, ?, 100, 100, 0)`
	const insertFactor = `INSERT INTO adjust_factor (symbol, ex_date, back_factor_e8) VALUES ('600000.SH', ?, 1)`

	minuteQuery := func(e *env, r barstore.Range) (int, error) {
		got, err := e.MinuteBars(ctx, r)
		return len(got), err
	}
	historyQuery := func(iv marketdata.Interval) func(*env, barstore.Range) (int, error) {
		return func(e *env, r barstore.Range) (int, error) {
			got, err := e.HistoryBars(ctx, iv, r)
			return len(got), err
		}
	}
	factorQuery := func(e *env, r barstore.Range) (int, error) {
		got, err := e.AdjustFactors(ctx, r)
		return len(got), err
	}
	odd := at(3, 9, 30).Add(time.Second).UnixNano()
	aligned := at(3, 9, 30).UnixNano()

	for _, tc := range []struct {
		name  string
		stmt  string
		args  []any
		query func(*env, barstore.Range) (int, error)
		// mention 是错误里应写明的时间。
		mention string
	}{
		{"1 分钟开始时刻不是整分钟", insert1m, []any{odd, 100}, minuteQuery, "2026-03-03T09:30:01+08:00"},
		{"1 分钟最高价低于最低价", insert1m, []any{aligned, 99}, minuteQuery, "2026-03-03T09:30:00+08:00"},
		{"5 分钟开始时刻不是整分钟", insert5m, []any{odd, 100}, historyQuery(marketdata.Interval5Min), "2026-03-03T09:30:01+08:00"},
		{"5 分钟最高价低于最低价", insert5m, []any{aligned, 99}, historyQuery(marketdata.Interval5Min), "2026-03-03T09:30:00+08:00"},
		{"日线交易日不存在", insert1d, []any{"2026-02-30", 100}, historyQuery(marketdata.IntervalDay), "2026-02-30"},
		{"日线交易日写法不严格", insert1d, []any{"2026-03-3", 100}, historyQuery(marketdata.IntervalDay), "2026-03-3"},
		{"日线最高价低于最低价", insert1d, []any{"2026-03-03", 99}, historyQuery(marketdata.IntervalDay), "2026-03-03"},
		{"除权除息日不存在", insertFactor, []any{"2026-02-30"}, factorQuery, "2026-02-30"},
		{"除权除息日带尾巴", insertFactor, []any{"2026-03-03 "}, factorQuery, "2026-03-03 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			// 同一查询范围里放一行好数据，确认不会只返回它。
			must(t, e.PutMinuteBars(ctx, barstore.StatusComputed, []marketdata.Bar{minute(sh, at(2, 9, 30), 1_000)}))
			must(t, e.PutHistoryBars(ctx, []marketdata.Bar{fiveMin(sh, at(2, 9, 30), 1_000), daily(sh, civil.Date{Year: 2026, Month: 2, Day: 2}, 1_000)}))
			must(t, e.PutAdjustFactors(ctx, []marketdata.AdjustFactor{factor(sh, civil.Date{Year: 2026, Month: 2, Day: 2}, 1)}))
			e.exec(t, tc.stmt, tc.args...)

			// 范围从 2 月起，包含坏行与好行。
			r := barstore.Range{Symbol: sh, From: civil.Date{Year: 2026, Month: 2, Day: 1}, To: day(31)}
			n, err := tc.query(e, r)
			if !errors.Is(err, barstore.ErrCorrupt) || n != 0 {
				t.Fatalf("n = %d, err = %v，期望 ErrCorrupt 且无部分结果", n, err)
			}
			if !strings.Contains(err.Error(), sh.String()) || !strings.Contains(err.Error(), tc.mention) {
				t.Errorf("错误应写明证券与时间 %q: %v", tc.mention, err)
			}
		})
	}

	// 标记受 CHECK 保护，只有绕过检查才能写出别的值；读出时同样不放行。
	t.Run("标记无效", func(t *testing.T) {
		e := newEnv(t)
		e.exec(t, "PRAGMA ignore_check_constraints = ON")
		e.exec(t, `INSERT INTO bar_1m (symbol, start_ns, status, open_e4, high_e4, low_e4, close_e4, volume) VALUES ('600000.SH', ?, 3, 100, 100, 100, 100, 0)`, aligned)
		e.exec(t, "PRAGMA ignore_check_constraints = OFF")
		if n, err := minuteQuery(e, all(sh)); !errors.Is(err, barstore.ErrCorrupt) || n != 0 {
			t.Fatalf("n = %d, err = %v，期望 ErrCorrupt", n, err)
		}
	})
}

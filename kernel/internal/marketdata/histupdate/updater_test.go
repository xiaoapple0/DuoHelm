package histupdate

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

var barKinds = []Kind{KindDay, Kind5Min}

func TestFirstRunRanges(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		target, day, minute civil.Date
	}{
		{date(2027, time.January, 4), date(2022, time.January, 5), date(2026, time.January, 5)},
		// target 是 2 月 29 日：减整年取 2 月 28 日。
		{date(2028, time.February, 29), date(2023, time.March, 1), date(2027, time.March, 1)},
		// 结果落在 2 月 29 日。
		{date(2025, time.February, 28), date(2020, time.February, 29), date(2024, time.February, 29)},
		{date(2028, time.March, 1), date(2023, time.March, 2), date(2027, time.March, 2)},
	} {
		for kind, want := range map[Kind]struct {
			first    civil.Date
			segments int
		}{KindDay: {tc.day, 5}, Kind5Min: {tc.minute, 1}} {
			e.src.reset()
			res := e.update(shStock, kind, tc.target)
			if res != (Result{State: StatePending}) {
				t.Errorf("%s %s: 结果 %+v", tc.target, kind, res)
			}
			reqs := e.src.barRequests
			if len(reqs) != want.segments {
				t.Fatalf("%s %s: %d 次请求，应为 %d", tc.target, kind, len(reqs), want.segments)
			}
			next := want.first
			for _, r := range reqs {
				if r.GetStartDate() != next.String() || r.GetSymbol() != "600000.SH" {
					t.Errorf("%s %s: 分段没有首尾相接: %v，应从 %s 起", tc.target, kind, r, next)
				}
				end, ok := parseDate(r.GetEndDate())
				if !ok {
					t.Fatalf("结束日 %q", r.GetEndDate())
				}
				next = end.AddDays(1)
			}
			if next != tc.target.AddDays(1) {
				t.Errorf("%s %s: 最后一段停在 %s", tc.target, kind, next.AddDays(-1))
			}
		}
	}
}

func TestMinuteBudgetBoundary(t *testing.T) {
	e := newEnv(t)
	for days, want := range map[int]int32{30: 5, 31: 10} {
		from := mar(1)
		e.setProgress(shStock, Kind5Min, from.String(), from.String())
		e.src.reset()
		e.update(shStock, Kind5Min, from.AddDays(days-1))
		if len(e.src.barRequests) != 1 || e.src.barRequests[0].GetMaxUpstreamRequests() != want {
			t.Errorf("%d 天: 请求 %v，上限应为 %d", days, e.src.barRequests, want)
		}
	}
}

func TestResumesFromProgress(t *testing.T) {
	e := newEnv(t)
	for _, kind := range barKinds {
		e.src.add(kind, 100000, mar(1), mar(2))
		if res := e.update(shStock, kind, mar(2)); res.State != StateDone || res.Through != mar(2) {
			t.Fatalf("%s: %+v", kind, res)
		}
		e.reopen()
		e.src.reset()
		e.src.add(kind, 200000, mar(2))
		e.src.add(kind, 300000, mar(3))
		res := e.update(shStock, kind, mar(3))
		if res.State != StateDone || res.Through != mar(3) {
			t.Errorf("%s: %+v", kind, res)
		}
		equal(t, kind.String()+"请求开始日", e.src.starts(), []string{"2027-03-02"})
		want := []string{"2027-03-01 100000", "2027-03-02 200000", "2027-03-03 300000"}
		if kind == Kind5Min {
			want = []string{
				"2027-03-01 09:30 100000", "2027-03-01 14:55 100000", "2027-03-02 09:30 200000",
				"2027-03-02 14:55 200000", "2027-03-03 09:30 300000", "2027-03-03 14:55 300000",
			}
		}
		equal(t, kind.String()+"库里的 K 线", e.opens(shStock, kind), want)
		p, ok, err := e.Progress(ctx, shStock, kind)
		if err != nil || !ok || p.Through != mar(3) {
			t.Errorf("%s: Progress = %+v %v %v", kind, p, ok, err)
		}
		if p.From != firstDay(kind, mar(2)) {
			t.Errorf("%s: from_day 变了: %s", kind, p.From)
		}
	}
}

func TestFailedRoundKeepsProgress(t *testing.T) {
	boom := fmt.Errorf("x: %w", history.ErrUnavailable)
	t.Run("首次取数", func(t *testing.T) {
		e := newEnv(t)
		target := date(2027, time.January, 4)
		// 第 1、2 段各有一根，第 5 段有一根。
		days := []civil.Date{date(2022, time.February, 1), date(2023, time.February, 1), date(2026, time.December, 1)}
		e.src.addDay(100000, days...)
		e.src.barErr, e.src.barErrAt = boom, 3
		res, err := e.Update(ctx, shStock, KindDay, target)
		if !errors.Is(err, history.ErrUnavailable) || res != (Result{}) {
			t.Fatalf("结果 %+v，错误 %v", res, err)
		}
		if got := e.progress(shStock, KindDay); got != "" {
			t.Errorf("进度应没有变化: %q", got)
		}
		equal(t, "前面各段保留", e.opens(shStock, KindDay), []string{"2022-02-01 100000", "2023-02-01 100000"})

		e.src.barErr = nil
		e.src.reset()
		if res := e.update(shStock, KindDay, target); res.Rows != 3 || res.Through != days[2] {
			t.Errorf("重做: %+v", res)
		}
		if got := e.src.starts(); len(got) != 5 || got[0] != "2022-01-05" {
			t.Errorf("应从原来的开始日整轮重做: %q", got)
		}
		if n := len(e.stored(shStock, KindDay)); n != 3 {
			t.Errorf("库里 %d 根，应为 3 根", n)
		}
	})
	for _, kind := range barKinds {
		t.Run("待查超过 366 天的"+kind.String(), func(t *testing.T) {
			e := newEnv(t)
			from := date(2025, time.January, 6)
			e.src.add(kind, 100000, from)
			e.update(shStock, kind, from)
			before := e.progress(shStock, kind)

			later := from.AddDays(100)
			target := from.AddDays(800) // 3 段
			e.src.add(kind, 200000, later)
			e.src.reset()
			e.src.barErr, e.src.barErrAt = boom, 2
			if _, err := e.Update(ctx, shStock, kind, target); !errors.Is(err, history.ErrUnavailable) {
				t.Fatalf("错误 %v", err)
			}
			if got := e.progress(shStock, kind); got != before {
				t.Errorf("进度应不变: %q，原来 %q", got, before)
			}
			rows := len(e.stored(shStock, kind))

			e.src.barErr = nil
			e.src.reset()
			res := e.update(shStock, kind, target)
			if res.State != StatePending || res.Through != later {
				t.Errorf("重做: %+v", res)
			}
			if got := e.src.starts(); len(got) != 3 || got[0] != from.String() {
				t.Errorf("应从原来的开始日整轮重做: %q", got)
			}
			if n := len(e.stored(shStock, kind)); n != rows {
				t.Errorf("重做后 %d 根，失败时已有 %d 根", n, rows)
			}
		})
	}
}

func TestEmptyRanges(t *testing.T) {
	target := date(2027, time.January, 4)
	// check 跑一轮，断言结果、进度，再断言下一轮请求的开始日。
	check := func(t *testing.T, e *env, kind Kind, state State, through civil.Date, nextStart civil.Date) {
		t.Helper()
		before := firstDay(kind, target)
		res := e.update(shStock, kind, target)
		if res.State != state || res.Through != through {
			t.Errorf("结果 %+v，应为 %v / %s", res, state, through)
		}
		want := ""
		if through != (civil.Date{}) {
			want = span(before, through)
		}
		if got := e.progress(shStock, kind); got != want {
			t.Errorf("进度 %q，应为 %q", got, want)
		}
		e.src.reset()
		e.update(shStock, kind, target)
		if got := e.src.starts(); len(got) == 0 || got[0] != nextStart.String() {
			t.Errorf("下一次请求从 %q 起，应从 %s 起", got, nextStart)
		}
	}
	t.Run("前几段为空最后一段有数据", func(t *testing.T) {
		e := newEnv(t)
		last := target.AddDays(-3)
		e.src.addDay(100000, last)
		check(t, e, KindDay, StatePending, last, last)
	})
	t.Run("前面有数据后几段为空", func(t *testing.T) {
		e := newEnv(t)
		old := date(2022, time.February, 1)
		e.src.addDay(100000, old)
		check(t, e, KindDay, StatePending, old, old)
	})
	for _, kind := range barKinds {
		t.Run("全部为空的"+kind.String(), func(t *testing.T) {
			e := newEnv(t)
			check(t, e, kind, StatePending, civil.Date{}, firstDay(kind, target))
		})
		t.Run("已有进度之后为空的"+kind.String(), func(t *testing.T) {
			e := newEnv(t)
			from, through := firstDay(kind, target), target.AddDays(-10)
			e.setProgress(shStock, kind, from.String(), through.String())
			check(t, e, kind, StatePending, through, through)
		})
		t.Run("只返回 through_day 当天的"+kind.String(), func(t *testing.T) {
			e := newEnv(t)
			from, through := firstDay(kind, target), target.AddDays(-10)
			e.src.add(kind, 100000, through)
			e.setProgress(shStock, kind, from.String(), through.String())
			check(t, e, kind, StatePending, through, through)
		})
	}
}

func TestNoTradeNeedsLaterBar(t *testing.T) {
	for _, kind := range barKinds {
		t.Run(kind.String()+"出现更晚的 K 线", func(t *testing.T) {
			e := newEnv(t)
			e.src.add(kind, 100000, mar(1))
			if res := e.update(shStock, kind, mar(2)); res.State != StatePending || res.Through != mar(1) {
				t.Fatalf("D 日缺数据: %+v", res)
			}
			e.src.add(kind, 100000, mar(3))
			if res := e.update(shStock, kind, mar(3)); res.State != StateDone || res.Through != mar(3) {
				t.Errorf("出现 D+1: %+v", res)
			}
		})
		t.Run(kind.String()+"数据晚到", func(t *testing.T) {
			e := newEnv(t)
			e.src.add(kind, 100000, mar(1))
			e.update(shStock, kind, mar(2))
			e.src.add(kind, 200000, mar(2))
			e.src.reset()
			if res := e.update(shStock, kind, mar(2)); res.State != StateDone || res.Through != mar(2) {
				t.Errorf("D 日晚到: %+v", res)
			}
			equal(t, "请求开始日", e.src.starts(), []string{"2027-03-01"})
			got := e.stored(shStock, kind)
			if len(got) == 0 || got[len(got)-1].TradeDate != mar(2) {
				t.Errorf("D 日数据没有入库: %v", got)
			}
		})
	}
}

func TestPartialDayStaysPending(t *testing.T) {
	e := newEnv(t)
	e.src.addFull(100000, mar(1))
	e.src.minute[mar(2)] = []*historyv1.Bar{minBar(mar(2), 9, 30, 200000), minBar(mar(2), 14, 50, 200000)}
	if res := e.update(shStock, Kind5Min, mar(2)); res.State != StatePending || res.Through != mar(1) || res.Rows != 4 {
		t.Fatalf("半天数据: %+v", res)
	}
	equal(t, "已有的几根写入", e.opens(shStock, Kind5Min), []string{
		"2027-03-01 09:30 100000", "2027-03-01 14:55 100000", "2027-03-02 09:30 200000", "2027-03-02 14:50 200000",
	})
	e.src.minute[mar(2)] = []*historyv1.Bar{
		minBar(mar(2), 9, 30, 300000), minBar(mar(2), 14, 50, 300000), minBar(mar(2), 14, 55, 300000),
	}
	if res := e.update(shStock, Kind5Min, mar(2)); res.State != StateDone || res.Through != mar(2) {
		t.Errorf("补全后: %+v", res)
	}
	equal(t, "覆盖", e.opens(shStock, Kind5Min), []string{
		"2027-03-01 09:30 100000", "2027-03-01 14:55 100000",
		"2027-03-02 09:30 300000", "2027-03-02 14:50 300000", "2027-03-02 14:55 300000",
	})
}

func TestDoneDoesNotRequest(t *testing.T) {
	e := newEnv(t)
	for _, kind := range barKinds {
		for _, through := range []civil.Date{mar(5), mar(8)} {
			e.setProgress(shStock, kind, "2027-03-01", through.String())
			res := e.update(shStock, kind, mar(5))
			if res != (Result{State: StateDone, Through: through}) {
				t.Errorf("%s through=%s: %+v", kind, through, res)
			}
		}
	}
	e.setProgress(shStock, KindAdjustFactor, "1990-01-01", "2027-03-05")
	if res := e.update(shStock, KindAdjustFactor, mar(5)); res != (Result{State: StateDone, Through: mar(5)}) {
		t.Errorf("复权因子: %+v", res)
	}
	if len(e.src.barRequests)+len(e.src.factorRequests) != 0 {
		t.Errorf("不应发请求: %v %v", e.src.barRequests, e.src.factorRequests)
	}
}

func TestBarsAreWrittenBeforeProgress(t *testing.T) {
	for _, tc := range []struct {
		kind  Kind
		table string
	}{{KindDay, "bar_1d"}, {Kind5Min, "bar_5m_history"}, {KindAdjustFactor, "adjust_factor"}} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			e := newEnv(t)
			if tc.kind == KindAdjustFactor {
				e.src.factors = []*historyv1.AdjustFactor{{ExDate: "2027-03-01", BackFactorE8: 100}}
			} else {
				e.src.add(tc.kind, 100000, mar(1))
			}
			count := func() int {
				if tc.kind == KindAdjustFactor {
					return len(e.factors(shStock))
				}
				return len(e.stored(shStock, tc.kind))
			}
			fail := func(table string) {
				e.exec(`CREATE TRIGGER broken BEFORE INSERT ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'broken'); END`)
				if _, err := e.Update(ctx, shStock, tc.kind, mar(1)); err == nil {
					t.Fatalf("写 %s 应失败", table)
				}
				e.exec(`DROP TRIGGER broken`)
				if got := e.progress(shStock, tc.kind); got != "" {
					t.Errorf("写 %s 失败后进度应不变: %q", table, got)
				}
			}
			fail(tc.table)
			if count() != 0 {
				t.Errorf("行情写入失败后库里有数据")
			}
			fail("history_update_progress")
			rows := count()
			if rows == 0 {
				t.Error("进度写入失败时行情应已在库里")
			}
			if res := e.update(shStock, tc.kind, mar(1)); res.State != StateDone || res.Through != mar(1) {
				t.Errorf("重试: %+v", res)
			}
			if count() != rows {
				t.Errorf("重试后 %d 条，原来 %d 条", count(), rows)
			}
		})
	}
}

func TestAdjustFactorsRefetchAll(t *testing.T) {
	e := newEnv(t)
	res := e.update(shStock, KindAdjustFactor, mar(1))
	if res != (Result{State: StateDone, Through: mar(1)}) {
		t.Fatalf("首次为空: %+v", res)
	}
	if got := e.progress(shStock, KindAdjustFactor); got != "1990-01-01 2027-03-01" {
		t.Errorf("进度 %q", got)
	}
	e.src.factors = []*historyv1.AdjustFactor{
		{ExDate: "2000-06-01", BackFactorE8: 200}, {ExDate: "2027-03-02", BackFactorE8: 150},
	}
	res = e.update(shStock, KindAdjustFactor, mar(2))
	if res != (Result{State: StateDone, Through: mar(2), Rows: 2}) {
		t.Errorf("新增: %+v", res)
	}
	e.src.factors = []*historyv1.AdjustFactor{
		{ExDate: "2000-06-01", BackFactorE8: 210}, {ExDate: "2027-03-02", BackFactorE8: 150},
	}
	res = e.update(shStock, KindAdjustFactor, mar(3))
	if res != (Result{State: StateDone, Through: mar(3), Rows: 2, Revised: 1}) {
		t.Errorf("旧值变化: %+v", res)
	}
	equal(t, "库里的因子", e.factors(shStock), []string{"2000-06-01 210", "2027-03-02 150"})
	var ends []string
	for _, r := range e.src.factorRequests {
		ends = append(ends, r.GetStartDate()+" "+r.GetEndDate())
	}
	equal(t, "每次请求全部历史", ends, []string{
		"1990-01-01 2027-03-01", "1990-01-01 2027-03-02", "1990-01-01 2027-03-03",
	})
}

func TestFactorProgressAheadOfTarget(t *testing.T) {
	e := newEnv(t)
	e.setProgress(shStock, KindAdjustFactor, "1990-01-01", "2027-03-20")
	res := e.update(shStock, KindAdjustFactor, mar(5))
	if res.State != StateDone || res.Through != mar(5) || len(e.src.factorRequests) != 1 {
		t.Errorf("结果 %+v，请求 %d 次", res, len(e.src.factorRequests))
	}
	if got := e.progress(shStock, KindAdjustFactor); got != "1990-01-01 2027-03-05" {
		t.Errorf("进度应改回 target: %q", got)
	}
}

func TestUnsupportedKinds(t *testing.T) {
	e := newEnv(t)
	res := e.update(szStock, KindAdjustFactor, mar(1))
	if res != (Result{State: StateUnsupported}) {
		t.Fatalf("真实的表: %+v", res)
	}
	e.unsupported = func(marketdata.Symbol, Kind) (string, bool) { return "测试", true }
	for _, kind := range []Kind{KindDay, Kind5Min, KindAdjustFactor} {
		if res := e.update(shStock, kind, mar(1)); res != (Result{State: StateUnsupported}) {
			t.Errorf("%s: %+v", kind, res)
		}
		if got := e.progress(shStock, kind); got != "" {
			t.Errorf("%s: 不应有进度: %q", kind, got)
		}
	}
	if len(e.src.barRequests)+len(e.src.factorRequests) != 0 {
		t.Errorf("不应发请求")
	}
	// 从表中移除后按首次范围取数。
	e.unsupported = func(marketdata.Symbol, Kind) (string, bool) { return "", false }
	e.update(shStock, KindDay, mar(1))
	if got := e.src.starts(); len(got) != 5 || got[0] != firstDay(KindDay, mar(1)).String() {
		t.Errorf("首次范围: %q", got)
	}
}

func TestUnsupportedTable(t *testing.T) {
	e := newEnv(t)
	unsupported := map[string]bool{"510300.SH 复权因子": true, "159915.SZ 复权因子": true, "000001.SZ 复权因子": true}
	n := 0
	for _, sym := range []marketdata.Symbol{shStock, szStock, shETF, szETF} {
		for _, kind := range []Kind{KindDay, Kind5Min, KindAdjustFactor} {
			n++
			reason, got := Unsupported(sym, kind)
			want := unsupported[sym.String()+" "+kind.String()]
			if got != want || (reason != "") != want {
				t.Errorf("Unsupported(%s, %s) = %q, %v，应为 %v", sym, kind, reason, got, want)
			}
		}
	}
	if n != 12 {
		t.Fatalf("检查了 %d 种组合", n)
	}
	for _, tc := range []struct {
		sym  marketdata.Symbol
		kind Kind
	}{{marketdata.Symbol{}, KindAdjustFactor}, {szStock, 0}, {szStock, 4}} {
		if reason, got := e.unsupported(tc.sym, tc.kind); got || reason != "" {
			t.Errorf("无效参数 (%s, %d) = %q, %v", tc.sym, tc.kind, reason, got)
		}
	}
}

func TestSourceErrorsPassThrough(t *testing.T) {
	limit := &history.DailyLimitError{}
	exhausted := status.Error(codes.ResourceExhausted, "次数不够")
	e := newEnv(t)
	for _, kind := range barKinds {
		e.setProgress(shStock, kind, "2027-03-01", "2027-03-01")
	}
	e.setProgress(shStock, KindAdjustFactor, "1990-01-01", "2027-03-01")
	for name, tc := range map[string]struct {
		err error
		ok  func(error) bool
	}{
		"ErrUnavailable": {history.ErrUnavailable, func(err error) bool { return errors.Is(err, history.ErrUnavailable) }},
		"ErrDailyLimit": {limit, func(err error) bool {
			var d *history.DailyLimitError
			return errors.Is(err, history.ErrDailyLimit) && errors.As(err, &d)
		}},
		"ErrBadUsage": {history.ErrBadUsage, func(err error) bool { return errors.Is(err, history.ErrBadUsage) }},
		"ErrClosed":   {history.ErrClosed, func(err error) bool { return errors.Is(err, history.ErrClosed) }},
		"取消":          {context.Canceled, func(err error) bool { return errors.Is(err, context.Canceled) }},
		"超时":          {context.DeadlineExceeded, func(err error) bool { return errors.Is(err, context.DeadlineExceeded) }},
		"gRPC 状态":     {exhausted, func(err error) bool { return status.Code(err) == codes.ResourceExhausted }},
	} {
		// 与入口一样再包一层。
		wrapped := fmt.Errorf("history: 调用插件: %w", tc.err)
		e.src.barErr, e.src.factorErr = wrapped, wrapped
		for _, kind := range []Kind{KindDay, Kind5Min, KindAdjustFactor} {
			before := e.progress(shStock, kind)
			res, err := e.Update(ctx, shStock, kind, mar(5))
			if !tc.ok(err) || errors.Is(err, ErrBadResponse) || res != (Result{}) {
				t.Errorf("%s %s: 结果 %+v，错误 %v", name, kind, res, err)
			}
			if got := e.progress(shStock, kind); got != before {
				t.Errorf("%s %s: 进度变了: %q", name, kind, got)
			}
		}
	}
}

func TestRejectsInvalidInput(t *testing.T) {
	e := newEnv(t)
	for name, tc := range map[string]struct {
		sym    marketdata.Symbol
		kind   Kind
		target civil.Date
	}{
		"无效证券":    {marketdata.Symbol{}, KindDay, mar(1)},
		"类别 0":    {shStock, 0, mar(1)},
		"类别 4":    {shStock, 4, mar(1)},
		"零值日期":    {shStock, KindDay, civil.Date{}},
		"不存在的日期":  {shStock, KindDay, date(2027, time.February, 30)},
		"早于 1990": {shStock, KindDay, date(1989, time.December, 31)},
		"不支持的类别与不合法的日期": {szStock, KindAdjustFactor, civil.Date{}},
	} {
		res, err := e.Update(ctx, tc.sym, tc.kind, tc.target)
		if !errors.Is(err, ErrInvalid) || res != (Result{}) {
			t.Errorf("%s: 结果 %+v，错误 %v", name, res, err)
		}
	}
	if len(e.src.barRequests)+len(e.src.factorRequests) != 0 {
		t.Error("不应发请求")
	}
	for _, tc := range []struct {
		sym  marketdata.Symbol
		kind Kind
	}{{marketdata.Symbol{}, KindDay}, {shStock, 0}} {
		if _, _, err := e.Progress(ctx, tc.sym, tc.kind); !errors.Is(err, ErrInvalid) {
			t.Errorf("Progress(%s, %d): %v", tc.sym, tc.kind, err)
		}
	}
	// 下限当天可用。
	e.update(shStock, KindAdjustFactor, date(1990, time.January, 1))
}

func TestCorruptProgress(t *testing.T) {
	e := newEnv(t)
	for _, kind := range []Kind{KindDay, Kind5Min, KindAdjustFactor} {
		for _, row := range [][2]string{
			{"2027-13-01", "2027-03-01"},
			{"2027-03-01", "abc"},
			{"2027-03-01", "2027-02-30"},
			{"2027-3-1", "2027-03-01"},
			{"", "2027-03-01"},
			{"2027-03-02", "2027-03-01"},
		} {
			e.setProgress(shStock, kind, row[0], row[1])
			before := e.progress(shStock, kind)
			res, err := e.Update(ctx, shStock, kind, mar(5))
			if !errors.Is(err, ErrCorrupt) || res != (Result{}) {
				t.Errorf("%s %q: 结果 %+v，错误 %v", kind, row, res, err)
			}
			if _, ok, err := e.Progress(ctx, shStock, kind); !errors.Is(err, ErrCorrupt) || ok {
				t.Errorf("%s %q: Progress ok=%v err=%v", kind, row, ok, err)
			}
			if got := e.progress(shStock, kind); got != before {
				t.Errorf("%s %q: 损坏的行被改成 %q", kind, row, got)
			}
		}
	}
	if len(e.src.barRequests)+len(e.src.factorRequests) != 0 {
		t.Error("不应发请求")
	}
}

func TestNewPanicsOnNil(t *testing.T) {
	e := newEnv(t)
	for name, f := range map[string]func(){
		"行情库": func() { New(nil, e.src) },
		"来源":  func() { New(e.m, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s为 nil 应 panic", name)
				}
			}()
			f()
		}()
	}
}

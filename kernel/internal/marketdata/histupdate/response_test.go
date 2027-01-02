package histupdate

import (
	"errors"
	"testing"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
)

// edit 在一根合格的 K 线上改出一处问题。
func edit(b *historyv1.Bar, f func(*historyv1.Bar)) *historyv1.Bar {
	f(b)
	return b
}

func TestBadBarsChangeNothing(t *testing.T) {
	e := newEnv(t)
	// 请求范围是 03-02 至 03-05。
	good := func(kind Kind) *historyv1.Bar {
		if kind == KindDay {
			return dayBar(mar(2), 100000)
		}
		return minBar(mar(2), 9, 30, 100000)
	}
	bad := func(kind Kind) *historyv1.Bar {
		if kind == KindDay {
			return dayBar(mar(3), 100000)
		}
		return minBar(mar(3), 9, 30, 100000)
	}
	common := map[string]func(*historyv1.Bar){
		"日期为空":    func(b *historyv1.Bar) { b.TradeDate = "" },
		"日期缺补零":   func(b *historyv1.Bar) { b.TradeDate = "2027-3-03" },
		"不存在的日期":  func(b *historyv1.Bar) { b.TradeDate = "2027-02-30" },
		"日期带空白":   func(b *historyv1.Bar) { b.TradeDate = "2027-03-03\n" },
		"最低价为 0":  func(b *historyv1.Bar) { b.LowPriceE4 = 0 },
		"开盘价高于最高": func(b *historyv1.Bar) { b.OpenPriceE4 = b.HighPriceE4 + 1 },
		"收盘价低于最低": func(b *historyv1.Bar) { b.ClosePriceE4 = b.LowPriceE4 - 1 },
		"成交量为负":   func(b *historyv1.Bar) { b.Volume = -1 },
	}
	// shift 把整根（含开始时刻）挪到另一天。
	shift := func(b *historyv1.Bar, day int) {
		b.TradeDate = mar(day).String()
		if b.StartTimeNs != nil {
			b.StartTimeNs = startNs(mar(day), 9, 30)
		}
	}
	cases := map[Kind]map[string][]*historyv1.Bar{KindDay: {}, Kind5Min: {}}
	for _, kind := range barKinds {
		for name, f := range common {
			cases[kind][name] = []*historyv1.Bar{good(kind), edit(bad(kind), f)}
		}
		cases[kind]["早于请求范围"] = []*historyv1.Bar{edit(bad(kind), func(b *historyv1.Bar) { shift(b, 1) }), good(kind)}
		cases[kind]["晚于请求范围"] = []*historyv1.Bar{good(kind), edit(bad(kind), func(b *historyv1.Bar) { shift(b, 6) })}
		cases[kind]["乱序"] = []*historyv1.Bar{bad(kind), good(kind)}
		cases[kind]["重复"] = []*historyv1.Bar{good(kind), good(kind)}
	}
	cases[KindDay]["日线带开始时刻"] = []*historyv1.Bar{good(KindDay), edit(bad(KindDay), func(b *historyv1.Bar) { b.StartTimeNs = startNs(mar(3), 9, 30) })}
	cases[KindDay]["日线带零值开始时刻"] = []*historyv1.Bar{good(KindDay), edit(bad(KindDay), func(b *historyv1.Bar) { b.StartTimeNs = new(int64) })}

	minute := func(ns *int64) []*historyv1.Bar {
		return []*historyv1.Bar{good(Kind5Min), edit(bad(Kind5Min), func(b *historyv1.Bar) { b.StartTimeNs = ns })}
	}
	cases[Kind5Min]["缺开始时刻"] = minute(nil)
	for name, hm := range map[string][2]int{
		"开盘前": {9, 25}, "非整 5 分钟": {9, 31}, "上午收盘": {11, 30}, "午间": {12, 0}, "下午开盘前": {12, 55}, "下午收盘": {15, 0},
	} {
		cases[Kind5Min][name] = minute(startNs(mar(3), hm[0], hm[1]))
	}
	withSecond := *startNs(mar(3), 9, 35) + int64(time.Second)
	cases[Kind5Min]["带秒"] = minute(&withSecond)
	withNano := *startNs(mar(3), 9, 35) + 1
	cases[Kind5Min]["带纳秒"] = minute(&withNano)
	cases[Kind5Min]["时刻与交易日不符"] = minute(startNs(mar(4), 9, 30))
	cases[Kind5Min]["同一时刻重复"] = []*historyv1.Bar{bad(Kind5Min), bad(Kind5Min)}
	cases[Kind5Min]["同一天内乱序"] = []*historyv1.Bar{minBar(mar(3), 9, 35, 100000), minBar(mar(3), 9, 30, 100000)}

	for _, kind := range barKinds {
		e.setProgress(shStock, kind, "2027-03-01", "2027-03-02")
		before := e.progress(shStock, kind)
		// 反例夹具的底子本身是合格的。
		e.src.rawBars = []*historyv1.Bar{good(kind), bad(kind)}
		if _, err := convertBars(shStock, kind, mar(2), mar(5), e.src.rawBars); err != nil {
			t.Fatalf("%s: 合格的响应被拒绝: %v", kind, err)
		}
		for name, bars := range cases[kind] {
			e.src.rawBars = bars
			res, err := e.Update(ctx, shStock, kind, mar(5))
			if !errors.Is(err, ErrBadResponse) || res != (Result{}) {
				t.Errorf("%s %s: 结果 %+v，错误 %v", kind, name, res, err)
			}
			if got := e.stored(shStock, kind); len(got) != 0 {
				t.Errorf("%s %s: 写入了 %v", kind, name, got)
			}
			if got := e.progress(shStock, kind); got != before {
				t.Errorf("%s %s: 进度变了: %q", kind, name, got)
			}
		}
	}
}

func TestBadFactorsChangeNothing(t *testing.T) {
	e := newEnv(t)
	f := func(date string, v int64) *historyv1.AdjustFactor {
		return &historyv1.AdjustFactor{ExDate: date, BackFactorE8: v}
	}
	e.src.factors = []*historyv1.AdjustFactor{f("2000-06-01", 200), f("2010-06-01", 300)}
	e.update(shStock, KindAdjustFactor, mar(1))
	local := e.factors(shStock)
	before := e.progress(shStock, KindAdjustFactor)
	a, b := f("2000-06-01", 201), f("2010-06-01", 301)
	for name, factors := range map[string][]*historyv1.AdjustFactor{
		"空响应":    nil,
		"缺一个":    {a},
		"换了一个日期": {a, f("2010-06-02", 301)},
		"因子为 0":  {a, b, f("2020-06-01", 0)},
		"因子为负":   {a, b, f("2020-06-01", -1)},
		"早于范围":   {f("1989-12-31", 100), a, b},
		"晚于范围":   {a, b, f("2027-03-06", 100)},
		"乱序":     {b, a},
		"重复":     {a, b, b},
		"日期不合法":  {a, b, f("2020-6-01", 100)},
		"日期不存在":  {a, b, f("2021-02-29", 100)},
	} {
		e.src.factors = factors
		res, err := e.Update(ctx, shStock, KindAdjustFactor, mar(5))
		if !errors.Is(err, ErrBadResponse) || res != (Result{}) {
			t.Errorf("%s: 结果 %+v，错误 %v", name, res, err)
		}
		equal(t, name+" 本地", e.factors(shStock), local)
		if got := e.progress(shStock, KindAdjustFactor); got != before {
			t.Errorf("%s: 进度变了: %q", name, got)
		}
	}
	// 本地晚于 target 的因子不要求出现在响应里。
	e.src.factors = []*historyv1.AdjustFactor{f("2000-06-01", 200)}
	if res := e.update(shStock, KindAdjustFactor, date(2005, time.January, 4)); res.State != StateDone {
		t.Errorf("结果 %+v", res)
	}
	equal(t, "本地不删除", e.factors(shStock), local)
}

package kline

import (
	"math"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// minuteBar 返回 d 当天第 i 个分钟位置的一根已走完的 1 分钟线，价格与位置有关。
func minuteBar(t *testing.T, d civil.Date, i int) Bar {
	t.Helper()
	start := slotStart(time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, zone), i)
	p := marketdata.Price(1000 + i)
	return Bar{Bar: marketdata.Bar{
		Symbol: symbol(t, "600000.SH"), Interval: marketdata.Interval1Min, TradeDate: d, Start: start,
		Open: p, High: p + 5, Low: p - 5, Close: p + 1, Volume: 10,
	}, Closed: true}
}

func minutesOf(t *testing.T, d civil.Date, from, to int) []Bar {
	var out []Bar
	for i := from; i < to; i++ {
		out = append(out, minuteBar(t, d, i))
	}
	return out
}

func aggregate(t *testing.T, in []Bar, to marketdata.Interval, now string) []Bar {
	t.Helper()
	out, err := Aggregate(in, to, at(now))
	if err != nil {
		t.Fatal(err)
	}
	checkBars(t, out)
	return out
}

func TestAggregateFullDays(t *testing.T) {
	testsandbox.New(t)
	prev := testDay.AddDays(-1)
	in := append(minutesOf(t, prev, 0, slots), minutesOf(t, testDay, 0, slots)...)
	for _, tc := range []struct {
		to      marketdata.Interval
		perDay  int
		minutes int
		starts  []string // 前几根与下午第一根
	}{
		{marketdata.Interval5Min, 48, 5, []string{"09:30", "09:35"}},
		{marketdata.Interval15Min, 16, 15, []string{"09:30", "09:45"}},
		{marketdata.Interval30Min, 8, 30, []string{"09:30", "10:00"}},
		{marketdata.Interval60Min, 4, 60, []string{"09:30", "10:30"}},
	} {
		out := aggregate(t, in, tc.to, "16:00:00")
		if len(out) != 2*tc.perDay {
			t.Fatalf("周期 %d 得到 %d 根，期望 %d", tc.to, len(out), 2*tc.perDay)
		}
		for i, want := range tc.starts {
			if got := out[i].Start.Format("15:04"); got != want {
				t.Errorf("周期 %d 第 %d 根开始于 %s", tc.to, i, got)
			}
		}
		for i, b := range out {
			first := (i % tc.perDay) * tc.minutes
			p := marketdata.Price(1000 + first)
			last := marketdata.Price(tc.minutes - 1)
			want := marketdata.Bar{
				Symbol: in[0].Symbol, Interval: tc.to, TradeDate: prev, Start: slotStart(at("00:00:00").AddDate(0, 0, -1), first),
				Open: p, High: p + last + 5, Low: p - 5, Close: p + last + 1, Volume: int64(10 * tc.minutes),
			}
			if i >= tc.perDay {
				want.TradeDate, want.Start = testDay, slotStart(at("00:00:00"), first)
			}
			if b.Bar != want || !b.Closed || b.Incomplete {
				t.Fatalf("周期 %d 第 %d 根 = %+v，期望 %+v", tc.to, i, b, want)
			}
		}
		if got := out[tc.perDay/2].Start.Format("15:04"); got != "13:00" {
			t.Errorf("周期 %d 下午第一根开始于 %s", tc.to, got)
		}
	}
	if out := aggregate(t, nil, marketdata.Interval5Min, "16:00:00"); len(out) != 0 {
		t.Errorf("空输入应返回空结果：%v", out)
	}
}

func TestAggregateFlags(t *testing.T) {
	testsandbox.New(t)
	five := func(t *testing.T, in []Bar, now string) []Bar {
		return aggregate(t, in, marketdata.Interval5Min, now)
	}
	check := func(t *testing.T, got Bar, start string, closed, incomplete bool) {
		t.Helper()
		if got.Start.Format("15:04") != start || got.Closed != closed || got.Incomplete != incomplete {
			t.Errorf("%s closed=%v incomplete=%v，期望 %s %v %v", got.Start.Format("15:04"), got.Closed, got.Incomplete, start, closed, incomplete)
		}
	}
	ongoing := minutesOf(t, testDay, 0, 3)
	ongoing[2].Closed = false
	check(t, five(t, ongoing, "09:32:30")[0], "09:30", false, false)
	check(t, five(t, ongoing, "09:35:02")[0], "09:30", false, true) // 09:33 已走完却缺
	check(t, five(t, ongoing, "09:35:03")[0], "09:30", true, true)

	full := minutesOf(t, testDay, 0, 5)
	check(t, five(t, full, "09:34:10")[0], "09:30", true, false) // 最后一分钟已走完
	full[4].Closed = false
	check(t, five(t, full, "09:34:10")[0], "09:30", false, false)
	full[1].Incomplete = true
	check(t, five(t, full, "09:34:10")[0], "09:30", false, true)

	// 缺第一分钟时开始时刻仍是周期起点；后面有更晚周期时本周期走完。
	gap := append(minutesOf(t, testDay, 1, 5), minuteBar(t, testDay, 10))
	gap[3].Closed = false
	out := five(t, gap, "09:30:00")
	if len(out) != 2 {
		t.Fatalf("没有成员的周期不应输出：%v", out)
	}
	check(t, out[0], "09:30", true, true)
	if out[0].Open != 1001 {
		t.Errorf("开盘价应取第一根：%d", out[0].Open)
	}

	// 午间：11:29 在 11:31 才走完。
	noon := minutesOf(t, testDay, 115, 119)
	check(t, five(t, noon, "11:30:59")[0], "11:25", false, false)
	check(t, five(t, noon, "11:31:00")[0], "11:25", true, true)
}

func TestAggregateErrors(t *testing.T) {
	testsandbox.New(t)
	now := at("16:00:00")
	good := func() []Bar { return minutesOf(t, testDay, 0, 3) }
	cases := map[string]func([]Bar){
		"乱序":    func(in []Bar) { in[0], in[1] = in[1], in[0] },
		"重复":    func(in []Bar) { in[1] = in[0] },
		"混入证券":  func(in []Bar) { in[2].Symbol = symbol(t, "000001.SZ") },
		"非 1 分": func(in []Bar) { in[1].Interval = marketdata.Interval5Min },
		"校验不过":  func(in []Bar) { in[2].Volume = -1 },
		"午休时刻":  func(in []Bar) { in[2].Start = at("12:00:00") },
		"开盘前":   func(in []Bar) { in[0].Start = at("09:29:00") },
		"收盘后":   func(in []Bar) { in[2].Start = at("15:00:00") },
		"成交量溢出": func(in []Bar) { in[0].Volume, in[1].Volume = math.MaxInt64, 1 },
	}
	for name, mutate := range cases {
		in := good()
		mutate(in)
		if out, err := Aggregate(in, marketdata.Interval5Min, now); err == nil || out != nil {
			t.Errorf("%s：应只返回错误，得到 %v %v", name, out, err)
		}
	}
	for _, to := range []marketdata.Interval{0, marketdata.Interval1Min, marketdata.IntervalDay} {
		if _, err := Aggregate(good(), to, now); err == nil {
			t.Errorf("周期 %d 应报错", to)
		}
	}
}

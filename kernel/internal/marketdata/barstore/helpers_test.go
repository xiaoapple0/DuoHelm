package barstore_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

var (
	ctx = context.Background()
	// cst 故意不复用被测包的时区对象：读出的时刻按偏移和瞬时值比较。
	cst = time.FixedZone("CST", 8*60*60)

	sh = mustSymbol("600000.SH") // 沪市股票
	sz = mustSymbol("159915.SZ") // 深市 ETF
)

func mustSymbol(s string) marketdata.Symbol {
	sym, err := marketdata.ParseSymbol(s)
	if err != nil {
		panic(err)
	}
	return sym
}

// env 是一套沙箱里真实迁移过的行情库。
type env struct {
	*barstore.Store
	st  *store.Store
	m   *store.Market
	dir string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	sb := testsandbox.New(t)
	return openEnv(t, filepath.Join(sb.DataHome, "duohelm"))
}

// openEnv 打开 dir 下的两个库。Close 登记在沙箱之后，所以先于沙箱清理执行。
func openEnv(t *testing.T, dir string) *env {
	t.Helper()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	m, err := st.OpenMarket(ctx)
	if err != nil {
		t.Fatalf("OpenMarket: %v", err)
	}
	return &env{Store: barstore.New(m), st: st, m: m, dir: dir}
}

// exec 绕过被测包直接执行 SQL（构造损坏数据与触发器）。
func (e *env) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if err := e.execErr(query, args...); err != nil {
		t.Fatalf("执行 %q: %v", query, err)
	}
}

func (e *env) execErr(query string, args ...any) error {
	return e.m.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
}

func day(d int) civil.Date { return civil.Date{Year: 2026, Month: time.March, Day: d} }

// at 是 2026 年 3 月 d 日 hh:mm（+08:00）。
func at(d, hh, mm int) time.Time { return time.Date(2026, time.March, d, hh, mm, 0, 0, cst) }

// bar 造一根合法的分钟级 K 线，price 同时决定四个价格与成交量，便于分辨是哪一次写入的值。
func bar(sym marketdata.Symbol, iv marketdata.Interval, start time.Time, price marketdata.Price) marketdata.Bar {
	return marketdata.Bar{
		Symbol: sym, Interval: iv, TradeDate: civil.DateOf(start), Start: start,
		Open: price, High: price + 30, Low: price - 20, Close: price + 10, Volume: int64(price) * 100,
	}
}

func minute(sym marketdata.Symbol, start time.Time, price marketdata.Price) marketdata.Bar {
	return bar(sym, marketdata.Interval1Min, start, price)
}

func fiveMin(sym marketdata.Symbol, start time.Time, price marketdata.Price) marketdata.Bar {
	return bar(sym, marketdata.Interval5Min, start, price)
}

func daily(sym marketdata.Symbol, date civil.Date, price marketdata.Price) marketdata.Bar {
	b := bar(sym, marketdata.IntervalDay, time.Time{}, price)
	b.TradeDate = date
	return b
}

func factor(sym marketdata.Symbol, date civil.Date, v int64) marketdata.AdjustFactor {
	return marketdata.AdjustFactor{Symbol: sym, ExDate: date, BackFactorE8: v}
}

func all(sym marketdata.Symbol) barstore.Range {
	return barstore.Range{Symbol: sym, From: day(1), To: day(31)}
}

// normalize 核对分钟线的开始时刻偏移为 +08:00，并换成同一个时区对象，之后可以用 == 比较整个结构体。
// 日线的开始时刻保持原样，期望值里是零值。
func normalize(t *testing.T, b marketdata.Bar) marketdata.Bar {
	t.Helper()
	if b.Interval != marketdata.IntervalDay {
		if _, offset := b.Start.Zone(); offset != 8*60*60 {
			t.Errorf("开始时刻偏移 = %d 秒，期望 +08:00", offset)
		}
		b.Start = b.Start.In(cst)
	}
	return b
}

func (e *env) minutes(t *testing.T, r barstore.Range) []barstore.MinuteBar {
	t.Helper()
	got, err := e.MinuteBars(ctx, r)
	if err != nil {
		t.Fatalf("MinuteBars: %v", err)
	}
	for i := range got {
		got[i].Bar = normalize(t, got[i].Bar)
	}
	return got
}

func (e *env) history(t *testing.T, iv marketdata.Interval, r barstore.Range) []marketdata.Bar {
	t.Helper()
	got, err := e.HistoryBars(ctx, iv, r)
	if err != nil {
		t.Fatalf("HistoryBars: %v", err)
	}
	for i := range got {
		got[i] = normalize(t, got[i])
	}
	return got
}

func (e *env) factors(t *testing.T, r barstore.Range) []marketdata.AdjustFactor {
	t.Helper()
	got, err := e.AdjustFactors(ctx, r)
	if err != nil {
		t.Fatalf("AdjustFactors: %v", err)
	}
	return got
}

// marked 把 K 线配上标记，作为期望值。
func marked(status barstore.Status, bars ...marketdata.Bar) []barstore.MinuteBar {
	out := []barstore.MinuteBar{}
	for _, b := range bars {
		out = append(out, barstore.MinuteBar{Bar: b, Status: status})
	}
	return out
}

func same[T comparable](t *testing.T, what string, got, want []T) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got  %+v\n want %+v", what, got, want)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

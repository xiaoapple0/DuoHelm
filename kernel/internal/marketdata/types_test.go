package marketdata

import (
	"math"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

var cst = time.FixedZone("CST", 8*60*60)

func testSymbol(t *testing.T) Symbol {
	t.Helper()
	s, err := ParseSymbol("600000.SH")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// checkValidate 对一份合法基准值逐个应用改动，断言接受或拒绝。
func checkValidate[T interface{ Validate() error }](t *testing.T, base func() T, ok, bad map[string]func(*T)) {
	t.Helper()
	if err := base().Validate(); err != nil {
		t.Fatalf("基准值应通过：%v", err)
	}
	for name, mutate := range ok {
		v := base()
		mutate(&v)
		if err := v.Validate(); err != nil {
			t.Errorf("%s：应通过，得到 %v", name, err)
		}
	}
	for name, mutate := range bad {
		v := base()
		mutate(&v)
		if err := v.Validate(); err == nil {
			t.Errorf("%s：应拒绝", name)
		}
	}
}

func TestSnapshotValidate(t *testing.T) {
	testsandbox.New(t)
	sym := testSymbol(t)
	base := func() Snapshot {
		return Snapshot{
			Symbol:     sym,
			ReceivedAt: time.Date(2026, 3, 2, 9, 31, 0, 500, cst),
			LastPrice:  100_000, OpenPrice: 99_000, PrevClose: 98_000,
			Volume: 1200,
			Bids:   []Level{{99_900, 100}, {99_800, 200}},
			Asks:   []Level{{100_000, 300}, {100_100, 400}},
		}
	}
	five := func(start, step Price) []Level {
		var out []Level
		for i := range 5 {
			out = append(out, Level{start + Price(i)*step, 1})
		}
		return out
	}
	noTrade := func(s *Snapshot) { s.LastPrice, s.OpenPrice, s.Volume = 0, 0, 0 }
	checkValidate(t, base, map[string]func(*Snapshot){
		"当天还没有成交":     noTrade,
		"没有昨收":        func(s *Snapshot) { s.PrevClose = 0 },
		"有价但累计成交量为 0": func(s *Snapshot) { s.Volume = 0 },
		"没有盘口":        func(s *Snapshot) { s.Bids, s.Asks = nil, nil },
		"集合竞价买一等于卖一":  func(s *Snapshot) { s.Bids[0].Price = s.Asks[0].Price },
		"每边恰好 5 档":    func(s *Snapshot) { s.Bids, s.Asks = five(99_900, -100), five(100_000, 100) },
		"档位挂单量为 0":    func(s *Snapshot) { s.Bids[0].Volume = 0 },
		"有来源时刻":       func(s *Snapshot) { s.SourceTime = s.ReceivedAt.Add(-time.Second) },
	}, map[string]func(*Snapshot){
		"代码零值":      func(s *Snapshot) { s.Symbol = Symbol{} },
		"缺收到时刻":     func(s *Snapshot) { s.ReceivedAt = time.Time{} },
		"只有来源时刻":    func(s *Snapshot) { s.SourceTime, s.ReceivedAt = s.ReceivedAt, time.Time{} },
		"最新价为负":     func(s *Snapshot) { s.LastPrice = -1 },
		"开盘价为负":     func(s *Snapshot) { s.OpenPrice = -1 },
		"昨收为负":      func(s *Snapshot) { s.PrevClose = -1 },
		"成交量为负":     func(s *Snapshot) { s.Volume = -1 },
		"只有最新价":     func(s *Snapshot) { s.OpenPrice = 0 },
		"只有开盘价":     func(s *Snapshot) { s.LastPrice, s.Volume = 0, 0 },
		"有成交量没有最新价": func(s *Snapshot) { s.LastPrice, s.OpenPrice = 0, 0 },
		"买档超过 5 档":  func(s *Snapshot) { s.Bids = append(five(99_900, -100), Level{1, 1}) },
		"卖档超过 5 档":  func(s *Snapshot) { s.Asks = append(five(100_000, 100), Level{math.MaxInt64, 1}) },
		"买档价格为 0":   func(s *Snapshot) { s.Bids[1].Price = 0 },
		"卖档价格为 0":   func(s *Snapshot) { s.Asks[0].Price = 0 },
		"买档价格为负":    func(s *Snapshot) { s.Bids[0].Price = -1 },
		"卖档挂单量为负":   func(s *Snapshot) { s.Asks[1].Volume = -1 },
		"买档挂单量为负":   func(s *Snapshot) { s.Bids[0].Volume = -1 },
		"买档价格相等":    func(s *Snapshot) { s.Bids[1].Price = s.Bids[0].Price },
		"买档递增":      func(s *Snapshot) { s.Bids[1].Price = s.Bids[0].Price + 1 },
		"卖档价格相等":    func(s *Snapshot) { s.Asks[1].Price = s.Asks[0].Price },
		"卖档递减":      func(s *Snapshot) { s.Asks[1].Price = s.Asks[0].Price - 1 },
	})
}

func TestSnapshotTime(t *testing.T) {
	testsandbox.New(t)
	// 两个时刻跨分钟：来源时刻在 09:31，收到时刻已到 09:32，归属按来源时刻。
	source := time.Date(2026, 3, 2, 9, 31, 59, 900_000_000, cst)
	received := time.Date(2026, 3, 2, 9, 32, 0, 100_000_000, cst)
	s := Snapshot{ReceivedAt: received, SourceTime: source}
	if got := s.Time(); !got.Equal(source) || got.Truncate(time.Minute).Minute() != 31 {
		t.Errorf("有来源时刻时 Time() = %v，期望 %v", got, source)
	}
	s.SourceTime = time.Time{}
	if got := s.Time(); !got.Equal(received) {
		t.Errorf("没有来源时刻时 Time() = %v，期望 %v", got, received)
	}
}

func TestBarValidate(t *testing.T) {
	testsandbox.New(t)
	sym := testSymbol(t)
	date := civil.Date{Year: 2026, Month: time.March, Day: 2}
	minute := func() Bar {
		return Bar{
			Symbol: sym, Interval: Interval1Min, TradeDate: date,
			Start: time.Date(2026, 3, 2, 9, 30, 0, 0, cst),
			Open:  100, High: 120, Low: 90, Close: 110, Volume: 500,
		}
	}
	price := map[string]func(*Bar){
		"最低价为 0":   func(b *Bar) { b.Low = 0 },
		"最低价为负":    func(b *Bar) { b.Low = -1 },
		"开盘价低于最低价": func(b *Bar) { b.Open = 89 },
		"开盘价高于最高价": func(b *Bar) { b.Open = 121 },
		"收盘价低于最低价": func(b *Bar) { b.Close = 89 },
		"收盘价高于最高价": func(b *Bar) { b.Close = 121 },
		"最高价低于最低价": func(b *Bar) { b.High = 80 },
		"成交量为负":    func(b *Bar) { b.Volume = -1 },
		"代码零值":     func(b *Bar) { b.Symbol = Symbol{} },
		"周期零值":     func(b *Bar) { b.Interval = 0 },
		"周期越界":     func(b *Bar) { b.Interval = IntervalDay + 1 },
		"交易日零值":    func(b *Bar) { b.TradeDate = civil.Date{} },
		"交易日不存在":   func(b *Bar) { b.TradeDate = civil.Date{Year: 2026, Month: time.February, Day: 30} },
		"缺开始时刻":    func(b *Bar) { b.Start = time.Time{} },
		"开始时刻带秒":   func(b *Bar) { b.Start = b.Start.Add(time.Second) },
		"开始时刻带纳秒":  func(b *Bar) { b.Start = b.Start.Add(time.Nanosecond) },
		"UTC 时刻":   func(b *Bar) { b.Start = b.Start.UTC() },
		"其他时区":     func(b *Bar) { b.Start = b.Start.In(time.FixedZone("JST", 9*60*60)) },
		"日期与交易日不同": func(b *Bar) { b.Start = b.Start.AddDate(0, 0, 1) },
	}
	checkValidate(t, minute, map[string]func(*Bar){
		"四价相等":   func(b *Bar) { b.Open, b.High, b.Low, b.Close = 100, 100, 100, 100 },
		"成交量为 0": func(b *Bar) { b.Volume = 0 },
		"5 分钟":   func(b *Bar) { b.Interval = Interval5Min },
		"15 分钟":  func(b *Bar) { b.Interval = Interval15Min },
		"30 分钟":  func(b *Bar) { b.Interval = Interval30Min },
		"60 分钟":  func(b *Bar) { b.Interval = Interval60Min },
	}, price)

	day := func() Bar {
		b := minute()
		b.Interval, b.Start = IntervalDay, time.Time{}
		return b
	}
	checkValidate(t, day, nil, map[string]func(*Bar){
		"日线带开始时刻": func(b *Bar) { b.Start = time.Date(2026, 3, 2, 0, 0, 0, 0, cst) },
		"日线价格不合法": func(b *Bar) { b.Close = 121 },
	})
}

func TestAdjustFactorValidate(t *testing.T) {
	testsandbox.New(t)
	sym := testSymbol(t)
	base := func() AdjustFactor {
		return AdjustFactor{Symbol: sym, ExDate: civil.Date{Year: 2026, Month: time.June, Day: 10}, BackFactorE8: 123_456_789}
	}
	checkValidate(t, base, map[string]func(*AdjustFactor){
		"最小正因子": func(f *AdjustFactor) { f.BackFactorE8 = 1 },
	}, map[string]func(*AdjustFactor){
		"代码零值":  func(f *AdjustFactor) { f.Symbol = Symbol{} },
		"日期零值":  func(f *AdjustFactor) { f.ExDate = civil.Date{} },
		"日期不存在": func(f *AdjustFactor) { f.ExDate.Day = 31 },
		"因子为 0": func(f *AdjustFactor) { f.BackFactorE8 = 0 },
		"因子为负":  func(f *AdjustFactor) { f.BackFactorE8 = -1 },
	})
}

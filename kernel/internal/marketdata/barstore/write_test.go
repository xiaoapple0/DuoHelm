package barstore_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// dataset 是四种数据各一批；price 决定取值，主键不随它变化。
type dataset struct {
	minutes, fives, days []marketdata.Bar
	factors              []marketdata.AdjustFactor
}

func sample(price marketdata.Price) dataset {
	var d dataset
	for _, sym := range []marketdata.Symbol{sh, sz} {
		idle := minute(sym, at(2, 9, 31), price)
		idle.Volume = 0
		d.minutes = append(d.minutes, minute(sym, at(2, 9, 30), price), idle)
		d.fives = append(d.fives, fiveMin(sym, at(2, 9, 30), price+1))
		d.days = append(d.days, daily(sym, day(2), price+2))
		d.factors = append(d.factors, factor(sym, day(2), int64(price)*100_000_000+1))
	}
	return d
}

func (e *env) put(t *testing.T, d dataset) {
	t.Helper()
	must(t, e.PutMinuteBars(ctx, barstore.StatusCorrected, d.minutes))
	// 5 分钟线与日线放在同一批里。
	must(t, e.PutHistoryBars(ctx, append(append([]marketdata.Bar{}, d.fives...), d.days...)))
	must(t, e.PutAdjustFactors(ctx, d.factors))
}

// requireDataset 核对库里恰好是 d：逐只证券读出四种数据。
func (e *env) requireDataset(t *testing.T, d dataset) {
	t.Helper()
	for i, sym := range []marketdata.Symbol{sh, sz} {
		same(t, sym.String()+" 1 分钟线", e.minutes(t, all(sym)), marked(barstore.StatusCorrected, d.minutes[2*i], d.minutes[2*i+1]))
		same(t, sym.String()+" 5 分钟线", e.history(t, marketdata.Interval5Min, all(sym)), d.fives[i:i+1])
		same(t, sym.String()+" 日线", e.history(t, marketdata.IntervalDay, all(sym)), d.days[i:i+1])
		same(t, sym.String()+" 复权因子", e.factors(t, all(sym)), d.factors[i:i+1])
	}
}

func TestRoundTrip(t *testing.T) {
	e := newEnv(t)
	d := sample(100_000)
	e.put(t, d)
	e.requireDataset(t, d)
	if got := e.history(t, marketdata.IntervalDay, all(sh)); !got[0].Start.IsZero() || got[0].Start != (time.Time{}) {
		t.Errorf("日线开始时刻应为零值: %v", got[0].Start)
	}
}

func TestNewPanicsOnNil(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New(nil) 应 panic")
		}
	}()
	barstore.New(nil)
}

func TestDataSurvivesReopen(t *testing.T) {
	e := newEnv(t)
	d := sample(100_000)
	e.put(t, d)
	computed := minute(sh, at(3, 10, 0), 5_000)
	must(t, e.PutMinuteBars(ctx, barstore.StatusComputed, []marketdata.Bar{computed}))
	must(t, e.st.Close())

	reopened := openEnv(t, e.dir)
	want := append(marked(barstore.StatusCorrected, d.minutes[0], d.minutes[1]), marked(barstore.StatusComputed, computed)...)
	same(t, "重开后的 1 分钟线", reopened.minutes(t, all(sh)), want)
	same(t, "重开后的 5 分钟线", reopened.history(t, marketdata.Interval5Min, all(sh)), d.fives[:1])
	same(t, "重开后的日线", reopened.history(t, marketdata.IntervalDay, all(sh)), d.days[:1])
	same(t, "重开后的复权因子", reopened.factors(t, all(sh)), d.factors[:1])
}

func TestPutIsIdempotentAndUpdates(t *testing.T) {
	e := newEnv(t)
	first := sample(100_000)
	e.put(t, first)
	e.put(t, first)
	e.requireDataset(t, first) // 条数不变

	second := sample(200_000)
	e.put(t, second)
	e.requireDataset(t, second)
}

func TestMinuteBarOverwriteRules(t *testing.T) {
	const computed, corrected = barstore.StatusComputed, barstore.StatusCorrected
	old := minute(sh, at(2, 9, 30), 1_000)
	next := minute(sh, at(2, 9, 30), 2_000)
	for _, tc := range []struct {
		name     string
		existing barstore.Status // 0 表示没有
		write    barstore.Status
		want     []barstore.MinuteBar
	}{
		{"没有时写自算", 0, computed, marked(computed, next)},
		{"没有时写已校正", 0, corrected, marked(corrected, next)},
		{"自算被自算覆盖", computed, computed, marked(computed, next)},
		{"自算被已校正覆盖", computed, corrected, marked(corrected, next)},
		{"已校正不被自算覆盖", corrected, computed, marked(corrected, old)},
		{"已校正被已校正覆盖", corrected, corrected, marked(corrected, next)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.existing != 0 {
				must(t, e.PutMinuteBars(ctx, tc.existing, []marketdata.Bar{old}))
			}
			must(t, e.PutMinuteBars(ctx, tc.write, []marketdata.Bar{next}))
			same(t, tc.name, e.minutes(t, all(sh)), tc.want)
		})
	}

	t.Run("同一批里已校正分钟保留、新分钟写入", func(t *testing.T) {
		e := newEnv(t)
		must(t, e.PutMinuteBars(ctx, corrected, []marketdata.Bar{old}))
		added := minute(sh, at(2, 9, 31), 3_000)
		must(t, e.PutMinuteBars(ctx, computed, []marketdata.Bar{next, added}))
		same(t, "混合批次", e.minutes(t, all(sh)), append(marked(corrected, old), marked(computed, added)...))
	})
}

// replaceFixture 写入三天、两只证券的自算数据，返回应当不受整天替换影响的部分。
func replaceFixture(t *testing.T, e *env) (before, target, after, other []marketdata.Bar) {
	t.Helper()
	before = []marketdata.Bar{minute(sh, at(2, 23, 59), 1_000)}
	target = []marketdata.Bar{
		minute(sh, at(3, 0, 0), 1_100), // 当天首分钟
		minute(sh, at(3, 9, 30), 1_200),
		minute(sh, at(3, 23, 59), 1_300), // 当天末分钟
	}
	after = []marketdata.Bar{minute(sh, at(4, 0, 0), 1_400)}
	other = []marketdata.Bar{minute(sz, at(3, 9, 30), 1_500)}
	for _, bars := range [][]marketdata.Bar{before, target, after, other} {
		must(t, e.PutMinuteBars(ctx, barstore.StatusComputed, bars))
	}
	return before, target, after, other
}

func TestReplaceMinuteDay(t *testing.T) {
	const computed, corrected = barstore.StatusComputed, barstore.StatusCorrected
	e := newEnv(t)
	before, _, after, other := replaceFixture(t, e)
	// 新一批里没有首尾两分钟，它们应被删除。
	fresh := []marketdata.Bar{minute(sh, at(3, 9, 30), 2_000), minute(sh, at(3, 9, 31), 2_100)}

	want := marked(computed, before...)
	want = append(want, marked(corrected, fresh...)...)
	want = append(want, marked(computed, after...)...)
	for range 2 { // 重复执行结果不变
		must(t, e.ReplaceMinuteDay(ctx, sh, day(3), fresh))
		same(t, "整天替换后", e.minutes(t, all(sh)), want)
		same(t, "其他证券", e.minutes(t, all(sz)), marked(computed, other...))
	}
}

func TestReplaceMinuteDayRollsBack(t *testing.T) {
	e := newEnv(t)
	must(t, e.PutMinuteBars(ctx, barstore.StatusCorrected, []marketdata.Bar{minute(sh, at(3, 9, 30), 1_000)}))
	must(t, e.PutMinuteBars(ctx, barstore.StatusComputed, []marketdata.Bar{minute(sh, at(3, 9, 31), 1_100)}))
	want := e.minutes(t, all(sh))

	failing := at(3, 9, 33)
	e.exec(t, "CREATE TRIGGER fail_one BEFORE INSERT ON bar_1m WHEN NEW.start_ns = "+
		itoa(failing.UnixNano())+" BEGIN SELECT RAISE(ABORT, 'injected failure'); END")
	err := e.ReplaceMinuteDay(ctx, sh, day(3), []marketdata.Bar{
		minute(sh, at(3, 9, 32), 2_000), minute(sh, failing, 2_100),
	})
	if err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("应返回触发器的错误: %v", err)
	}
	same(t, "回滚后原数据与标记", e.minutes(t, all(sh)), want)
}

func TestReplaceMinuteDayRejectsInvalid(t *testing.T) {
	e := newEnv(t)
	replaceFixture(t, e)
	want := e.minutes(t, all(sh))
	good := minute(sh, at(3, 10, 0), 2_000)
	broken := good
	broken.Low = 0
	for name, tc := range map[string]struct {
		sym  marketdata.Symbol
		day  civil.Date
		bars []marketdata.Bar
	}{
		"空批次":    {sh, day(3), nil},
		"空切片":    {sh, day(3), []marketdata.Bar{}},
		"缺证券代码":  {marketdata.Symbol{}, day(3), []marketdata.Bar{good}},
		"日期不合法":  {sh, civil.Date{Year: 2026, Month: 2, Day: 30}, []marketdata.Bar{good}},
		"证券不符":   {sh, day(3), []marketdata.Bar{good, minute(sz, at(3, 10, 1), 2_000)}},
		"日期不符":   {sh, day(3), []marketdata.Bar{good, minute(sh, at(4, 10, 1), 2_000)}},
		"周期不符":   {sh, day(3), []marketdata.Bar{good, fiveMin(sh, at(3, 10, 5), 2_000)}},
		"日线":     {sh, day(3), []marketdata.Bar{daily(sh, day(3), 2_000)}},
		"有一条不合规": {sh, day(3), []marketdata.Bar{good, broken}},
		"重复主键":   {sh, day(3), []marketdata.Bar{good, good}},
		"超过上限":   {sh, day(3), minuteRun(20_001)},
	} {
		if err := e.ReplaceMinuteDay(ctx, tc.sym, tc.day, tc.bars); !errors.Is(err, barstore.ErrInvalid) {
			t.Errorf("%s: err = %v，期望 ErrInvalid", name, err)
		}
	}
	same(t, "原数据不变", e.minutes(t, all(sh)), want)
}

// minuteRun 造 n 根连续的 1 分钟线（跨日），从 3 月 1 日 00:00 起。
func minuteRun(n int) []marketdata.Bar {
	out := make([]marketdata.Bar, n)
	for i := range out {
		out[i] = minute(sh, at(1, 0, 0).Add(time.Duration(i)*time.Minute), 10_000)
	}
	return out
}

func TestPutRejectsWholeBatch(t *testing.T) {
	e := newEnv(t)
	okMinute := minute(sh, at(2, 9, 30), 1_000)
	okFive := fiveMin(sh, at(2, 9, 35), 1_000)
	okDay := daily(sh, day(2), 1_000)
	okFactor := factor(sh, day(2), 100_000_000)
	broken := minute(sh, at(2, 9, 31), 1_000)
	broken.High = broken.Low - 1
	// 同一瞬时换一个时区对象表示，仍是同一主键。
	sameInstant := okMinute
	sameInstant.Start = okMinute.Start.In(time.FixedZone("other", 8*60*60))
	// 超出 Unix 纳秒范围：Validate 本身放行，写进去会溢出。
	far := minute(sh, time.Date(2300, 1, 2, 9, 30, 0, 0, cst), 1_000)
	farFive := fiveMin(sh, time.Date(1600, 1, 2, 9, 30, 0, 0, cst), 1_000)

	putMinutes := func(status barstore.Status, bars ...marketdata.Bar) func() error {
		return func() error { return e.PutMinuteBars(ctx, status, bars) }
	}
	putHistory := func(bars ...marketdata.Bar) func() error {
		return func() error { return e.PutHistoryBars(ctx, bars) }
	}
	putFactors := func(factors ...marketdata.AdjustFactor) func() error {
		return func() error { return e.PutAdjustFactors(ctx, factors) }
	}
	const computed = barstore.StatusComputed
	for name, put := range map[string]func() error{
		"1 分钟：一条不合规":   putMinutes(computed, okMinute, broken),
		"1 分钟：重复主键":    putMinutes(computed, okMinute, sameInstant),
		"1 分钟：超过上限":    putMinutes(computed, minuteRun(20_001)...),
		"1 分钟：标记零值":    putMinutes(0, okMinute),
		"1 分钟：标记越界":    putMinutes(3, okMinute),
		"1 分钟：空批次标记无效": putMinutes(0),
		"1 分钟：5 分钟线":   putMinutes(computed, okMinute, okFive),
		"1 分钟：日线":      putMinutes(computed, okDay),
		"1 分钟：超出纳秒范围":  putMinutes(computed, okMinute, far),
		"历史：一条不合规":     putHistory(okFive, okDay, broken),
		"历史：5 分钟重复主键":  putHistory(okFive, okFive),
		"历史：日线重复主键":    putHistory(okDay, okDay),
		"历史：超过上限":      putHistory(minuteRun(20_001)...),
		"历史：超出纳秒范围":    putHistory(okDay, farFive),
		"历史：周期无效":      putHistory(okDay, bar(sh, 0, at(2, 9, 30), 1_000)),
		"因子：一条不合规":     putFactors(okFactor, factor(sh, day(3), 0)),
		"因子：重复主键":      putFactors(okFactor, factor(sh, day(2), 2)),
		"因子：超过上限":      putFactors(make([]marketdata.AdjustFactor, 20_001)...),
	} {
		if err := put(); !errors.Is(err, barstore.ErrInvalid) {
			t.Errorf("%s: err = %v，期望 ErrInvalid", name, err)
		}
	}
	// 周期不支持时说明原因。
	for iv, want := range map[marketdata.Interval]string{
		marketdata.Interval1Min:  "PutMinuteBars",
		marketdata.Interval15Min: "不保存",
		marketdata.Interval30Min: "不保存",
		marketdata.Interval60Min: "不保存",
	} {
		err := e.PutHistoryBars(ctx, []marketdata.Bar{okDay, bar(sh, iv, at(2, 10, 0), 1_000)})
		if !errors.Is(err, barstore.ErrInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("历史写入周期 %d: err = %v，期望含 %q 的 ErrInvalid", iv, err, want)
		}
	}
	for _, table := range []string{"bar_1m", "bar_5m_history", "bar_1d", "adjust_factor"} {
		var n int
		must(t, e.m.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n))
		if n != 0 {
			t.Errorf("%s 应一条都没有写入，实际 %d", table, n)
		}
	}

	// 空批次直接成功；恰好 20,000 条可以写入。
	must(t, e.PutMinuteBars(ctx, computed, nil))
	must(t, e.PutHistoryBars(ctx, nil))
	must(t, e.PutAdjustFactors(ctx, nil))
	full := minuteRun(20_000)
	began := time.Now()
	must(t, e.PutMinuteBars(ctx, computed, full))
	t.Logf("写入 20,000 根 1 分钟线用时 %s", time.Since(began))
	var n int
	must(t, e.m.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM bar_1m").Scan(&n))
	if n != len(full) {
		t.Errorf("应写入 %d 条，实际 %d", len(full), n)
	}
}

// 类型错误在库里就被挡住（STRICT），不会等到读取时才发现。
func TestSchemaRejectsWrongTypes(t *testing.T) {
	e := newEnv(t)
	for _, stmt := range []string{
		`INSERT INTO bar_1m VALUES ('600000.SH', 0, 1, 10, 10, 'abc', 10, 0)`,
		`INSERT INTO bar_5m_history VALUES ('600000.SH', 0, 10, 10, 10, 10, 1.5)`,
		`INSERT INTO bar_1d VALUES ('600000.SH', '2026-03-02', 'x', 10, 10, 10, 0)`,
		`INSERT INTO adjust_factor VALUES ('600000.SH', '2026-03-02', 'abc')`,
	} {
		if err := e.execErr(stmt); err == nil {
			t.Errorf("类型错误的写入应被拒绝: %s", stmt)
		}
	}
}

func TestClosedStoreReturnsError(t *testing.T) {
	e := newEnv(t)
	d := sample(100_000)
	e.put(t, d)
	must(t, e.st.Close())

	for name, write := range map[string]func() error{
		"PutMinuteBars":    func() error { return e.PutMinuteBars(ctx, barstore.StatusComputed, d.minutes) },
		"ReplaceMinuteDay": func() error { return e.ReplaceMinuteDay(ctx, sh, day(2), d.minutes[:2]) },
		"PutHistoryBars":   func() error { return e.PutHistoryBars(ctx, d.days) },
		"PutAdjustFactors": func() error { return e.PutAdjustFactors(ctx, d.factors) },
	} {
		if err := write(); !errors.Is(err, store.ErrClosed) {
			t.Errorf("%s: err = %v，期望 ErrClosed", name, err)
		}
	}

	if got, err := e.MinuteBars(ctx, all(sh)); err == nil || got != nil {
		t.Errorf("MinuteBars: %v, %v", got, err)
	}
	for _, iv := range []marketdata.Interval{marketdata.Interval5Min, marketdata.IntervalDay} {
		if got, err := e.HistoryBars(ctx, iv, all(sh)); err == nil || got != nil {
			t.Errorf("HistoryBars(%d): %v, %v", iv, got, err)
		}
	}
	if got, err := e.AdjustFactors(ctx, all(sh)); err == nil || got != nil {
		t.Errorf("AdjustFactors: %v, %v", got, err)
	}
}

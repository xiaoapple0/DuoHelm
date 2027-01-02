package histupdate

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// 历史行情的唯一入口必须能直接当来源用。
var _ Source = (*history.Client)(nil)

var (
	ctx = context.Background()

	shStock = mustSymbol("600000.SH")
	szStock = mustSymbol("000001.SZ")
	shETF   = mustSymbol("510300.SH")
	szETF   = mustSymbol("159915.SZ")

	// cst 故意不复用被测包的时区对象。
	cst = time.FixedZone("CST", 8*60*60)
)

func mustSymbol(s string) marketdata.Symbol {
	sym, err := marketdata.ParseSymbol(s)
	if err != nil {
		panic(err)
	}
	return sym
}

func date(y int, m time.Month, d int) civil.Date { return civil.Date{Year: y, Month: m, Day: d} }

// mar 是 2027 年 3 月的某一天。
func mar(d int) civil.Date { return date(2027, time.March, d) }

// dayBar 造一根合法的日线，price 同时决定四个价格与成交量，便于分辨是哪一次返回的值。
func dayBar(d civil.Date, price int64) *historyv1.Bar {
	return &historyv1.Bar{
		TradeDate: d.String(), OpenPriceE4: price, HighPriceE4: price + 30, LowPriceE4: price - 20,
		ClosePriceE4: price + 10, Volume: price * 100,
	}
}

// startNs 是 d 当天 hh:mm（+08:00）的 Unix 纳秒。
func startNs(d civil.Date, hh, mm int) *int64 {
	ns := time.Date(d.Year, d.Month, d.Day, hh, mm, 0, 0, cst).UnixNano()
	return &ns
}

func minBar(d civil.Date, hh, mm int, price int64) *historyv1.Bar {
	b := dayBar(d, price)
	b.StartTimeNs = startNs(d, hh, mm)
	return b
}

// fakeSource 按请求范围返回编造的数据，并记录、检查每个请求。
type fakeSource struct {
	t *testing.T

	day     map[civil.Date]*historyv1.Bar
	minute  map[civil.Date][]*historyv1.Bar
	factors []*historyv1.AdjustFactor // 原样返回，不按请求范围过滤

	// barErr、factorErr 非空时对应的查询失败；barErrAt 大于 0 时只有第 barErrAt 次（从 1 起）失败。
	barErr    error
	barErrAt  int
	factorErr error
	// rawBars 非 nil 时 ListBars 原样返回它，不按请求范围过滤。
	rawBars []*historyv1.Bar

	barRequests    []*historyv1.ListBarsRequest
	factorRequests []*historyv1.ListAdjustFactorsRequest
}

func newSource(t *testing.T) *fakeSource {
	return &fakeSource{t: t, day: map[civil.Date]*historyv1.Bar{}, minute: map[civil.Date][]*historyv1.Bar{}}
}

func (f *fakeSource) addDay(price int64, days ...civil.Date) {
	for _, d := range days {
		f.day[d] = dayBar(d, price)
	}
}

// addFull 给每一天放一份完整的 5 分钟线（首根与 14:55 那一根，中间允许缺）。
func (f *fakeSource) addFull(price int64, days ...civil.Date) {
	for _, d := range days {
		f.minute[d] = []*historyv1.Bar{minBar(d, 9, 30, price), minBar(d, 14, 55, price)}
	}
}

// add 按类别放数据：日线一根，5 分钟线一份完整的一天。
func (f *fakeSource) add(kind Kind, price int64, days ...civil.Date) {
	if kind == KindDay {
		f.addDay(price, days...)
	} else {
		f.addFull(price, days...)
	}
}

// reset 清掉已记录的请求。
func (f *fakeSource) reset() { f.barRequests, f.factorRequests = nil, nil }

// starts 返回各次 K 线请求的开始日。
func (f *fakeSource) starts() []string {
	var out []string
	for _, r := range f.barRequests {
		out = append(out, r.GetStartDate())
	}
	return out
}

func (f *fakeSource) ListBars(_ context.Context, req *historyv1.ListBarsRequest) (*historyv1.ListBarsResponse, error) {
	f.barRequests = append(f.barRequests, req)
	from, ok1 := parseDate(req.GetStartDate())
	to, ok2 := parseDate(req.GetEndDate())
	if !ok1 || !ok2 || from.Compare(to) > 0 {
		f.t.Errorf("请求的日期范围不合法: %q 至 %q", req.GetStartDate(), req.GetEndDate())
		return &historyv1.ListBarsResponse{}, nil
	}
	days := 0
	for d := from; d.Compare(to) <= 0; d = d.AddDays(1) {
		days++
	}
	if days > 366 {
		f.t.Errorf("一次查了 %d 天，超过 366", days)
	}
	budget := int32(5)
	if req.GetInterval() == historyv1.BarInterval_BAR_INTERVAL_FIVE_MINUTES && days > 30 {
		budget = 10
	}
	if req.GetMaxUpstreamRequests() != budget {
		f.t.Errorf("%s %d 天的请求次数上限是 %d，应为 %d", req.GetInterval(), days, req.GetMaxUpstreamRequests(), budget)
	}
	if f.barErr != nil && (f.barErrAt == 0 || f.barErrAt == len(f.barRequests)) {
		return nil, f.barErr
	}
	if f.rawBars != nil {
		return &historyv1.ListBarsResponse{Bars: f.rawBars}, nil
	}
	var keys []civil.Date
	if req.GetInterval() == historyv1.BarInterval_BAR_INTERVAL_DAY {
		keys = slices.Collect(maps.Keys(f.day))
	} else {
		keys = slices.Collect(maps.Keys(f.minute))
	}
	slices.SortFunc(keys, civil.Date.Compare)
	resp := &historyv1.ListBarsResponse{}
	for _, d := range keys {
		if d.Compare(from) < 0 || d.Compare(to) > 0 {
			continue
		}
		if req.GetInterval() == historyv1.BarInterval_BAR_INTERVAL_DAY {
			resp.Bars = append(resp.Bars, f.day[d])
		} else {
			resp.Bars = append(resp.Bars, f.minute[d]...)
		}
	}
	return resp, nil
}

func (f *fakeSource) ListAdjustFactors(_ context.Context, req *historyv1.ListAdjustFactorsRequest) (*historyv1.ListAdjustFactorsResponse, error) {
	f.factorRequests = append(f.factorRequests, req)
	if req.GetStartDate() != "1990-01-01" || req.GetMaxUpstreamRequests() != 5 {
		f.t.Errorf("复权因子请求应从 1990-01-01 起、上限 5 次: %v", req)
	}
	if f.factorErr != nil {
		return nil, f.factorErr
	}
	return &historyv1.ListAdjustFactorsResponse{Factors: f.factors}, nil
}

// env 是一套沙箱里真实迁移过的行情库，加上假来源。
type env struct {
	*Updater
	t   *testing.T
	src *fakeSource
	st  *store.Store
	m   *store.Market
	dir string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	sb := testsandbox.New(t)
	e := &env{t: t, src: newSource(t), dir: filepath.Join(sb.DataHome, "duohelm")}
	e.open()
	// 登记在沙箱之后，所以先于沙箱清理执行。
	t.Cleanup(func() {
		if err := e.st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return e
}

func (e *env) open() {
	e.t.Helper()
	st, err := store.Open(ctx, e.dir)
	if err != nil {
		e.t.Fatalf("store.Open: %v", err)
	}
	m, err := st.OpenMarket(ctx)
	if err != nil {
		e.t.Fatalf("OpenMarket: %v", err)
	}
	e.st, e.m, e.Updater = st, m, New(m, e.src)
}

// reopen 关闭并重新打开数据目录。
func (e *env) reopen() {
	e.t.Helper()
	if err := e.st.Close(); err != nil {
		e.t.Fatalf("Close: %v", err)
	}
	e.open()
}

func (e *env) update(sym marketdata.Symbol, kind Kind, target civil.Date) Result {
	e.t.Helper()
	res, err := e.Update(ctx, sym, kind, target)
	if err != nil {
		e.t.Fatalf("Update(%s, %s, %s): %v", sym, kind, target, err)
	}
	return res
}

// exec 绕过被测包直接执行 SQL（构造进度行与触发器）。
func (e *env) exec(query string, args ...any) {
	e.t.Helper()
	if err := e.m.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		e.t.Fatalf("执行 %q: %v", query, err)
	}
}

func (e *env) setProgress(sym marketdata.Symbol, kind Kind, from, through string) {
	e.t.Helper()
	e.exec(`INSERT OR REPLACE INTO history_update_progress (symbol, kind, from_day, through_day) VALUES (?, ?, ?, ?)`,
		sym.String(), int(kind), from, through)
}

// progress 返回进度的文本形式，没有进度时返回空串。直接读表，不经被测包的校验。
func (e *env) progress(sym marketdata.Symbol, kind Kind) string {
	e.t.Helper()
	rows, err := e.m.DB().QueryContext(ctx,
		`SELECT from_day || ' ' || through_day FROM history_update_progress WHERE symbol = ? AND kind = ?`, sym.String(), int(kind))
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out string
	for rows.Next() {
		if err := rows.Scan(&out); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func span(from, through civil.Date) string { return from.String() + " " + through.String() }

// stored 返回库里某只证券某周期的全部 K 线。
func (e *env) stored(sym marketdata.Symbol, kind Kind) []marketdata.Bar {
	e.t.Helper()
	iv := marketdata.IntervalDay
	if kind == Kind5Min {
		iv = marketdata.Interval5Min
	}
	got, err := barstore.New(e.m).HistoryBars(ctx, iv,
		barstore.Range{Symbol: sym, From: date(1980, time.January, 1), To: date(2100, time.December, 31)})
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

// opens 返回库里各根 K 线的“日期 开盘价”。
func (e *env) opens(sym marketdata.Symbol, kind Kind) []string {
	e.t.Helper()
	var out []string
	for _, b := range e.stored(sym, kind) {
		s := b.TradeDate.String()
		if kind == Kind5Min {
			s += b.Start.In(cst).Format(" 15:04")
		}
		out = append(out, s+" "+strconv.FormatInt(int64(b.Open), 10))
	}
	return out
}

func (e *env) factors(sym marketdata.Symbol) []string {
	e.t.Helper()
	got, err := barstore.New(e.m).AdjustFactors(ctx,
		barstore.Range{Symbol: sym, From: date(1980, time.January, 1), To: date(2100, time.December, 31)})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, f := range got {
		out = append(out, f.ExDate.String()+" "+strconv.FormatInt(f.BackFactorE8, 10))
	}
	return out
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got  %q\n want %q", what, got, want)
	}
}

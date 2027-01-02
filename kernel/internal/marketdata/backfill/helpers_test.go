package backfill

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/intraday"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// failsafe 只防测试永远挂住，正常路径从不等它。
const failsafe = 20 * time.Second

var ctx = context.Background()

// 测试用的交易日：2027-03-01 是周一。数据全部人工编造。
var (
	monday = civil.Date{Year: 2027, Month: time.March, Day: 1}

	symA = mustSymbol("600000.SH")
	symB = mustSymbol("600004.SH")
)

func mustSymbol(s string) marketdata.Symbol {
	sym, err := marketdata.ParseSymbol(s)
	if err != nil {
		panic(err)
	}
	return sym
}

// bj 是周一的某个北京时间。
func bj(h, m, s int) time.Time {
	return time.Date(monday.Year, monday.Month, monday.Day, h, m, s, 0, beijing)
}

// fakeClock 是可控的时钟。定时器像系统实现一样按创建时算出的时长到点：advance 同时推进单调时间与墙上时间，
// set 只改墙上时间、不触发定时器。
type fakeClock struct {
	mu      sync.Mutex
	wall    time.Time
	mono    time.Duration
	timers  []*fakeTimer
	created chan struct{} // 每建一个定时器送一个信号（满了就丢）
}

type fakeTimer struct {
	clock *fakeClock
	due   time.Duration
	ch    chan time.Time
	done  bool
}

func newClock(at time.Time) *fakeClock {
	return &fakeClock{wall: at, created: make(chan struct{}, 4096)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *fakeClock) NewTimer(at time.Time) scheduler.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, due: c.mono + at.Sub(c.wall), ch: make(chan time.Time, 1)}
	c.timers = append(c.timers, t)
	c.fireLocked()
	select {
	case c.created <- struct{}{}:
	default:
	}
	return t
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.done
	t.done = true
	return was
}

func (c *fakeClock) fireLocked() {
	c.timers = slices.DeleteFunc(c.timers, func(t *fakeTimer) bool {
		if !t.done && t.due <= c.mono {
			t.done = true
			t.ch <- c.wall
		}
		return t.done
	})
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall, c.mono = c.wall.Add(d), c.mono+d
	c.fireLocked()
}

func (c *fakeClock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = at
}

// receive 带兜底时限地收一个值。
func receive[T any](t *testing.T, ch <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-ch:
	case <-time.After(failsafe):
		t.Fatal("等信号超时")
	}
	return v
}

// querier 是假的实时契约客户端。
type querier func(context.Context, *realtimev1.GetIntradayBarsRequest) (*realtimev1.GetIntradayBarsResponse, error)

func (q querier) GetIntradayBars(ctx context.Context, r *realtimev1.GetIntradayBarsRequest, _ ...grpc.CallOption) (*realtimev1.GetIntradayBarsResponse, error) {
	return q(ctx, r)
}

func connectTo(q Querier) func(context.Context) (Querier, error) {
	return func(context.Context) (Querier, error) { return q, nil }
}

// wireBar 编造一根契约 K 线：价格单位 0.0001 元。
func wireBar(start time.Time, price, volume int64) *realtimev1.Bar {
	return &realtimev1.Bar{
		StartTimeNs: start.UnixNano(), OpenPriceE4: price, HighPriceE4: price + 200, LowPriceE4: price - 100,
		ClosePriceE4: price + 100, Volume: volume,
	}
}

// newStore 在沙箱里打开一个真实的行情库。
func newStore(t *testing.T) *barstore.Store {
	t.Helper()
	sb := testsandbox.New(t)
	st, err := store.Open(ctx, filepath.Join(sb.DataHome, "duohelm"))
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
	return barstore.New(m)
}

// barsDB 是行情库里测试用到的两个方法，*barstore.Store 与 [memBars] 都满足。
type barsDB interface {
	Bars
	MinuteBars(context.Context, barstore.Range) ([]barstore.MinuteBar, error)
}

// memBars 是内存里的行情库，覆盖规则与 barstore 相同：自算不覆盖已校正。
type memBars struct {
	mu   sync.Mutex
	rows map[marketdata.Symbol]map[int64]barstore.MinuteBar
}

func newMemBars() *memBars {
	return &memBars{rows: map[marketdata.Symbol]map[int64]barstore.MinuteBar{}}
}

func (m *memBars) PutMinuteBars(_ context.Context, status barstore.Status, bars []marketdata.Bar) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, b := range bars {
		if m.rows[b.Symbol] == nil {
			m.rows[b.Symbol] = map[int64]barstore.MinuteBar{}
		}
		if old, ok := m.rows[b.Symbol][b.Start.Unix()]; ok && old.Status == barstore.StatusCorrected && status == barstore.StatusComputed {
			continue
		}
		m.rows[b.Symbol][b.Start.Unix()] = barstore.MinuteBar{Bar: b, Status: status}
	}
	return nil
}

func (m *memBars) MinuteBars(_ context.Context, r barstore.Range) ([]barstore.MinuteBar, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Values(m.rows[r.Symbol])), nil
}

// hookBars 在行情库外面加失败注入与阻塞。
type hookBars struct {
	barsDB
	mu     sync.Mutex
	putErr error         // 下一次写入返回它
	gate   chan struct{} // 非 nil 时写入等它关闭或 ctx 结束
	onPut  chan context.Context
}

func (h *hookBars) PutMinuteBars(ctx context.Context, status barstore.Status, bars []marketdata.Bar) error {
	h.mu.Lock()
	err, gate, onPut := h.putErr, h.gate, h.onPut
	h.putErr = nil
	h.mu.Unlock()
	if onPut != nil {
		onPut <- ctx
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	return h.barsDB.PutMinuteBars(ctx, status, bars)
}

// rows 返回库里一只证券当天的 1 分钟线，键是 "15:04"。
func rows(t *testing.T, db barsDB, sym marketdata.Symbol) map[string]barstore.MinuteBar {
	t.Helper()
	list, err := db.MinuteBars(ctx, barstore.Range{Symbol: sym, From: monday, To: monday})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]barstore.MinuteBar{}
	for _, r := range list {
		out[r.Start.In(beijing).Format("15:04")] = r
	}
	return out
}

func keys(m map[string]barstore.MinuteBar) []string { return slices.Sorted(maps.Keys(m)) }

// span 返回 from 到 to（含两端）之间交易时段内的分钟。
func span(from, to time.Time) []time.Time {
	var out []time.Time
	for at := from; !at.After(to); at = at.Add(time.Minute) {
		if inSession(at) {
			out = append(out, at)
		}
	}
	return out
}

// barsAt 编造 sym 在 starts 各分钟的 K 线，价格随分钟变化；base 用来区分库里原有的与来源给的。
func barsAt(sym marketdata.Symbol, base int64, starts ...time.Time) []marketdata.Bar {
	var out []marketdata.Bar
	for _, at := range starts {
		price := marketdata.Price(base + int64(at.Hour()*60+at.Minute()))
		out = append(out, marketdata.Bar{
			Symbol: sym, Interval: marketdata.Interval1Min, TradeDate: monday, Start: at,
			Open: price, High: price + 2, Low: price - 1, Close: price + 1, Volume: int64(at.Minute()) + 1,
		})
	}
	return out
}

// allDay 是全天 240 根。
func allDay(sym marketdata.Symbol) []marketdata.Bar {
	return barsAt(sym, 200_000, span(bj(9, 30, 0), bj(14, 59, 0))...)
}

func active(sym marketdata.Symbol, since time.Time) intraday.SymbolState {
	return intraday.SymbolState{Symbol: sym, Active: true, ActiveSince: since}
}

func inactive(sym marketdata.Symbol) intraday.SymbolState { return intraday.SymbolState{Symbol: sym} }

// fakeLedger 是假账本。Gaps 像真实账本一样扣掉库里已有的分钟：已校正的一律扣掉，自算的只有不在 distrusted 里才扣。
type fakeLedger struct {
	mu         sync.Mutex
	db         barsDB
	view       intraday.BookView
	bookErr    error
	gaps       map[marketdata.Symbol][]time.Time
	grow       func() []time.Time // 非 nil 时代替 gaps：缺口随时间增加
	gapsErr    map[marketdata.Symbol]error
	distrusted map[int64]bool
	reads      map[marketdata.Symbol]int
}

func newLedger(db barsDB, symbols ...intraday.SymbolState) *fakeLedger {
	return &fakeLedger{
		db: db, view: intraday.BookView{Date: monday, Symbols: symbols}, gaps: map[marketdata.Symbol][]time.Time{},
		gapsErr: map[marketdata.Symbol]error{}, distrusted: map[int64]bool{}, reads: map[marketdata.Symbol]int{},
	}
}

func (l *fakeLedger) set(mutate func(*fakeLedger)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	mutate(l)
}

// since 改一只证券的生效时刻。
func (l *fakeLedger) since(sym marketdata.Symbol, at time.Time) {
	l.set(func(l *fakeLedger) {
		for i, s := range l.view.Symbols {
			if s.Symbol == sym {
				l.view.Symbols[i] = active(sym, at)
			}
		}
	})
}

func (l *fakeLedger) remove(sym marketdata.Symbol) {
	l.set(func(l *fakeLedger) {
		l.view.Symbols = slices.DeleteFunc(slices.Clone(l.view.Symbols), func(s intraday.SymbolState) bool { return s.Symbol == sym })
	})
}

func (l *fakeLedger) readCount(sym marketdata.Symbol) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reads[sym]
}

func (l *fakeLedger) Book() (intraday.BookView, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.bookErr != nil {
		return intraday.BookView{}, l.bookErr
	}
	v := l.view
	v.Symbols = slices.Clone(v.Symbols)
	return v, nil
}

func (l *fakeLedger) Gaps(ctx context.Context, sym marketdata.Symbol) (civil.Date, []time.Time, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.bookErr != nil {
		return civil.Date{}, nil, l.bookErr
	}
	if !slices.ContainsFunc(l.view.Symbols, func(s intraday.SymbolState) bool { return s.Symbol == sym }) {
		return civil.Date{}, nil, intraday.ErrNotSubscribed
	}
	l.reads[sym]++
	if err := l.gapsErr[sym]; err != nil {
		return civil.Date{}, nil, err
	}
	stored, err := l.db.MinuteBars(ctx, barstore.Range{Symbol: sym, From: l.view.Date, To: l.view.Date})
	if err != nil {
		return civil.Date{}, nil, err
	}
	have := map[int64]bool{}
	for _, r := range stored {
		have[r.Start.Unix()] = r.Status == barstore.StatusCorrected || !l.distrusted[r.Start.Unix()]
	}
	all := l.gaps[sym]
	if l.grow != nil {
		all = l.grow()
	}
	var out []time.Time
	for _, at := range all {
		if !have[at.Unix()] {
			out = append(out, at)
		}
	}
	return l.view.Date, out, nil
}

type call struct {
	sym   marketdata.Symbol
	round int
}

// fakeSource 是假的取数入口，记下每次查询发生在第几轮。
type fakeSource struct {
	mu    sync.Mutex
	round int
	calls []call
	fn    func(context.Context, marketdata.Symbol) ([]marketdata.Bar, error) // nil 表示返回全天
}

func (f *fakeSource) Fetch(ctx context.Context, sym marketdata.Symbol, _ civil.Date) ([]marketdata.Bar, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call{sym, f.round})
	fn := f.fn
	f.mu.Unlock()
	if fn == nil {
		return allDay(sym), nil
	}
	return fn(ctx, sym)
}

func (f *fakeSource) answer(fn func(context.Context, marketdata.Symbol) ([]marketdata.Bar, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fn = fn
}

// empty 让来源答复“没有数据”。
func empty(context.Context, marketdata.Symbol) ([]marketdata.Bar, error) { return nil, nil }

// broken 让查询失败。
func broken(context.Context, marketdata.Symbol) ([]marketdata.Bar, error) {
	return nil, errors.New("测试：查询失败")
}

func (f *fakeSource) setRound(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.round = n
}

// roundsOf 返回 sym 被查询的轮次。
func (f *fakeSource) roundsOf(sym marketdata.Symbol) []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for _, c := range f.calls {
		if c.sym == sym {
			out = append(out, c.round)
		}
	}
	return out
}

// in 返回第 round 轮依次查询的证券。
func (f *fakeSource) in(round int) []marketdata.Symbol {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []marketdata.Symbol
	for _, c := range f.calls {
		if c.round == round {
			out = append(out, c.sym)
		}
	}
	return out
}

func (f *fakeSource) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// logs 收集日志记录。
type logs struct {
	mu      sync.Mutex
	records []slog.Record
}

func (l *logs) Enabled(context.Context, slog.Level) bool { return true }
func (l *logs) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logs) WithGroup(string) slog.Handler            { return l }

func (l *logs) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, r.Clone())
	return nil
}

// attr 返回含 msg 的各条日志里 key 的值。
func (l *logs) attr(msg, key string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, r := range l.records {
		if !strings.Contains(r.Message, msg) {
			continue
		}
		value := ""
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == key {
				value = a.Value.String()
			}
			return true
		})
		out = append(out, value)
	}
	return out
}

func (l *logs) count(msg string) int { return len(l.attr(msg, "")) }

// harness 用假时钟、假账本和假取数运行一个 Service，经 trace 钩子按轮同步，不靠固定等待。
type harness struct {
	t      *testing.T
	clock  *fakeClock
	db     *hookBars
	ledger *fakeLedger
	src    *fakeSource
	logs   *logs
	svc    *Service
	done   chan struct{} // 每轮结束送一个
	n      int           // 当前轮次，从 0 起
}

// newHarness 建一个还没启动的服务；db 为 nil 时用内存行情库。
func newHarness(t *testing.T, at time.Time, db barsDB, symbols ...intraday.SymbolState) *harness {
	t.Helper()
	if db == nil {
		testsandbox.New(t)
		db = newMemBars()
	}
	h := &harness{t: t, clock: newClock(at), db: &hookBars{barsDB: db}, src: &fakeSource{}, logs: &logs{}, done: make(chan struct{}, 4096)}
	h.ledger = newLedger(h.db, symbols...)
	svc, err := New(Options{Book: h.ledger, Fetcher: h.src, Bars: h.db, Clock: h.clock, Logger: slog.New(h.logs)})
	if err != nil {
		t.Fatal(err)
	}
	svc.trace = func() { h.done <- struct{}{} }
	h.svc = svc
	t.Cleanup(func() { closeService(t, svc) })
	return h
}

func closeService(t *testing.T, svc *Service) {
	t.Helper()
	cctx, cancel := context.WithTimeout(context.Background(), failsafe)
	defer cancel()
	if err := svc.Close(cctx); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// start 启动服务并等第 0 轮结束。
func (h *harness) start() {
	h.t.Helper()
	if err := h.svc.Start(); err != nil {
		h.t.Fatal(err)
	}
	receive(h.t, h.done)
}

// next 让时间过去一轮的间隔，并等这一轮结束。
func (h *harness) next() {
	h.t.Helper()
	h.n++
	h.src.setRound(h.n)
	h.clock.advance(roundPeriod)
	receive(h.t, h.done)
}

// runTo 一直走到第 n 轮结束。
func (h *harness) runTo(n int) {
	h.t.Helper()
	for h.n < n {
		h.next()
	}
}

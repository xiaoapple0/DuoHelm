package runner

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/histupdate"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// failsafe 只是“测试不会永远挂住”的保险，正常路径从不等它。
const failsafe = 20 * time.Second

var (
	ctx = context.Background()
	cst = time.FixedZone("CST", 8*60*60)
)

func mar(d int) civil.Date { return civil.Date{Year: 2027, Month: time.March, Day: d} }

// at 是 2027 年 3 月 d 日 hh:mm（+08:00）。3 月 5 日是周五。
func at(d, hh, mm int) time.Time { return time.Date(2027, time.March, d, hh, mm, 0, 0, cst) }

func symbols(codes ...string) []marketdata.Symbol {
	out := make([]marketdata.Symbol, len(codes))
	for i, c := range codes {
		sym, err := marketdata.ParseSymbol(c)
		if err != nil {
			panic(err)
		}
		out[i] = sym
	}
	return out
}

// stocks 返回 n 只沪市股票（600000.SH 起），三类数据都支持。
func stocks(n int) []marketdata.Symbol {
	codes := make([]string, n)
	for i := range codes {
		codes[i] = fmt.Sprintf("%d.SH", 600000+i)
	}
	return symbols(codes...)
}

// fakeClock 默认自动推进：创建定时器就把时间拨到它的到点时刻并送出，等待时长记在 waits 里，Run 因此可以同步执行。
// manual 为真时定时器只在 AdvanceTo 越过它时到点。
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	manual  bool
	waits   []time.Duration
	timers  []*fakeTimer
	changed chan struct{} // 定时器增减时关闭
	onWait  func()        // 自动模式下每次等待调用一次
}

type fakeTimer struct {
	c      *fakeClock
	at     time.Time
	ch     chan time.Time
	active bool
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.active
	t.active = false
	return was
}

func newClock(now time.Time) *fakeClock { return &fakeClock{now: now, changed: make(chan struct{})} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(when time.Time) scheduler.Timer {
	c.mu.Lock()
	t := &fakeTimer{c: c, at: when, ch: make(chan time.Time, 1), active: true}
	var hook func()
	if !c.manual {
		c.waits = append(c.waits, when.Sub(c.now))
		if when.After(c.now) {
			c.now = when
		}
		hook = c.onWait
	}
	c.timers = append(c.timers, t)
	c.fireLocked()
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return t
}

func (c *fakeClock) fireLocked() {
	for _, t := range c.timers {
		if t.active && !t.at.After(c.now) {
			t.active = false
			t.ch <- c.now
		}
	}
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *fakeClock) AdvanceTo(when time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = when
	c.fireLocked()
}

// waitTimer 阻塞到出现一个到点时刻为 when 的有效定时器；when 为零值时任意有效定时器都算。
func (c *fakeClock) waitTimer(t *testing.T, when time.Time) {
	t.Helper()
	timeout := time.After(failsafe)
	for {
		c.mu.Lock()
		found := false
		for _, tm := range c.timers {
			found = found || (tm.active && (when.IsZero() || tm.at.Equal(when)))
		}
		changed := c.changed
		c.mu.Unlock()
		if found {
			return
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("没有等到定时器 %s", when)
		}
	}
}

type call struct {
	sym    string
	kind   histupdate.Kind
	target civil.Date
	waits  int // 调用发生时已经等待过的次数
}

// fakeItems 记录每次调用；fn 为 nil 时一律成功并写入 1 条。n 是全部调用里的第几次（从 1 起）。
type fakeItems struct {
	clock *fakeClock
	fn    func(ctx context.Context, c call, n int) (histupdate.Result, error)

	mu    sync.Mutex
	calls []call
}

func done(rows int) (histupdate.Result, error) {
	return histupdate.Result{State: histupdate.StateDone, Rows: rows}, nil
}

func pending() (histupdate.Result, error) {
	return histupdate.Result{State: histupdate.StatePending}, nil
}

func fail(err error) (histupdate.Result, error) { return histupdate.Result{}, err }

func (f *fakeItems) Update(ctx context.Context, sym marketdata.Symbol, kind histupdate.Kind, target civil.Date) (histupdate.Result, error) {
	c := call{sym: sym.String(), kind: kind, target: target}
	if f.clock != nil {
		f.clock.mu.Lock()
		c.waits = len(f.clock.waits)
		f.clock.mu.Unlock()
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	n := len(f.calls)
	f.mu.Unlock()
	if f.fn == nil {
		return done(1)
	}
	return f.fn(ctx, c, n)
}

func (f *fakeItems) snapshot() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

type fakeUniverse struct {
	mu   sync.Mutex
	snap universe.Snapshot
}

func newUniverse(syms []marketdata.Symbol) *fakeUniverse {
	return &fakeUniverse{snap: universe.Snapshot{IndexReady: true, All: syms}}
}

func (u *fakeUniverse) set(ready bool, syms []marketdata.Symbol) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.snap = universe.Snapshot{IndexReady: ready, All: syms}
}

func (u *fakeUniverse) Current() (universe.Snapshot, <-chan struct{}) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.snap, nil
}

// harness 是接着假 Items 与假名单的 Runner。
type harness struct {
	*Runner
	items *fakeItems
	uni   *fakeUniverse
	clock *fakeClock
	logs  *bytes.Buffer
	// dataDir 是沙箱里的主库目录（只有接真实引擎的测试用）。
	dataDir string
}

func newHarness(t *testing.T, syms []marketdata.Symbol) *harness {
	t.Helper()
	sb := testsandbox.New(t)
	h := &harness{uni: newUniverse(syms), clock: newClock(at(5, 20, 0)), logs: &bytes.Buffer{}}
	h.dataDir = filepath.Join(sb.DataHome, "duohelm")
	h.items = &fakeItems{clock: h.clock}
	r, err := New(Options{Items: h.items, Universe: h.uni, Clock: h.clock, Logger: slog.New(slog.NewTextHandler(h.logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	h.Runner = r
	return h
}

func scheduled(when time.Time) scheduler.RunInfo {
	return scheduler.RunInfo{TaskID: TaskID, RunID: "run", ScheduledFor: when}
}

func (h *harness) run() error { return h.Run(ctx, scheduled(at(5, 20, 0))) }

// fakeSource 对请求范围内 days 里的每一天返回一根日线或一份完整的 5 分钟线，复权因子固定一条。
type fakeSource struct {
	days  []civil.Date
	price int64
	// hook 非 nil 时在返回数据前调用；req 形如 "day 600000.SH"。它返回错误则本次查询失败。
	hook func(ctx context.Context, req string) error

	mu   sync.Mutex
	reqs []string
}

func (f *fakeSource) record(ctx context.Context, req string) error {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	if f.hook != nil {
		return f.hook(ctx, req)
	}
	return nil
}

// take 返回并清空已记录的请求，相邻的重复项（分段查询）合并。
func (f *fakeSource) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.reqs {
		if len(out) == 0 || out[len(out)-1] != r {
			out = append(out, r)
		}
	}
	f.reqs = nil
	return out
}

func (f *fakeSource) ListBars(ctx context.Context, req *historyv1.ListBarsRequest) (*historyv1.ListBarsResponse, error) {
	minute := req.GetInterval() == historyv1.BarInterval_BAR_INTERVAL_FIVE_MINUTES
	kind := "day"
	if minute {
		kind = "5min"
	}
	if err := f.record(ctx, kind+" "+req.GetSymbol()); err != nil {
		return nil, err
	}
	resp := &historyv1.ListBarsResponse{}
	for _, d := range f.days {
		if s := d.String(); s < req.GetStartDate() || s > req.GetEndDate() {
			continue
		}
		bar := func() *historyv1.Bar {
			return &historyv1.Bar{TradeDate: d.String(), OpenPriceE4: f.price, HighPriceE4: f.price, LowPriceE4: f.price, ClosePriceE4: f.price, Volume: 100}
		}
		if !minute {
			resp.Bars = append(resp.Bars, bar())
			continue
		}
		for _, hm := range [][2]int{{9, 30}, {14, 55}} {
			b := bar()
			ns := time.Date(d.Year, d.Month, d.Day, hm[0], hm[1], 0, 0, cst).UnixNano()
			b.StartTimeNs = &ns
			resp.Bars = append(resp.Bars, b)
		}
	}
	return resp, nil
}

func (f *fakeSource) ListAdjustFactors(ctx context.Context, req *historyv1.ListAdjustFactorsRequest) (*historyv1.ListAdjustFactorsResponse, error) {
	if err := f.record(ctx, "factor "+req.GetSymbol()); err != nil {
		return nil, err
	}
	return &historyv1.ListAdjustFactorsResponse{Factors: []*historyv1.AdjustFactor{{ExDate: "2027-01-04", BackFactorE8: 100_000_000}}}, nil
}

// marketEnv 是沙箱里真实迁移过的行情库。
type marketEnv struct {
	t   *testing.T
	dir string
	st  *store.Store
	m   *store.Market
}

func newMarketEnv(t *testing.T) *marketEnv {
	t.Helper()
	sb := testsandbox.New(t)
	e := &marketEnv{t: t, dir: filepath.Join(sb.DataHome, "duohelm")}
	e.open()
	t.Cleanup(func() {
		if err := e.st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return e
}

func (e *marketEnv) open() {
	e.t.Helper()
	st, err := store.Open(ctx, e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	m, err := st.OpenMarket(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	e.st, e.m = st, m
}

// runner 用真实的 Updater 接 src。
func (e *marketEnv) runner(src *fakeSource, syms []marketdata.Symbol) *Runner {
	e.t.Helper()
	r, err := New(Options{
		Items: histupdate.New(e.m, src), Universe: newUniverse(syms), Clock: newClock(at(5, 20, 0)),
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *marketEnv) exec(query string, args ...any) {
	e.t.Helper()
	if err := e.m.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
}

// through 返回一项进度的 through_day，没有进度时返回空串。
func (e *marketEnv) through(sym marketdata.Symbol, kind histupdate.Kind) string {
	e.t.Helper()
	p, ok, err := histupdate.New(e.m, &fakeSource{}).Progress(ctx, sym, kind)
	if err != nil {
		e.t.Fatal(err)
	}
	if !ok {
		return ""
	}
	return p.Through.String()
}

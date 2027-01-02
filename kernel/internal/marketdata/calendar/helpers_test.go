package calendar

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// failsafe 只防测试永远挂住，正常路径从不等它。
const failsafe = 20 * time.Second

var ctx = context.Background()

func date(y int, m time.Month, d int) civil.Date { return civil.Date{Year: y, Month: m, Day: d} }

// bj 返回北京时间的某个时刻。
func bj(y int, m time.Month, d, h int) time.Time {
	loc, err := scheduler.Location()
	if err != nil {
		panic(err)
	}
	return time.Date(y, m, d, h, 0, 0, 0, loc)
}

// 测试默认起点：周一。
var testStart = bj(2027, time.March, 1, 10)

// fakeClock 是可手动推进的时钟。每创建一个定时器就往 sleeps 送出它的时刻，测试据此知道对方已经处理完、正在等待。
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	sleeps chan time.Time
}

type fakeTimer struct {
	clock *fakeClock
	at    time.Time
	ch    chan time.Time
	done  bool
}

func newClock(at time.Time) *fakeClock {
	return &fakeClock{now: at, sleeps: make(chan time.Time, 4096)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(at time.Time) scheduler.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, at: at, ch: make(chan time.Time, 1)}
	if at.After(c.now) {
		c.timers = append(c.timers, t)
	} else {
		t.done = true
		t.ch <- c.now
	}
	c.sleeps <- at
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

// fireLocked 触发满足 due 的定时器（持有 c.mu）。
func (c *fakeClock) fireLocked(due func(*fakeTimer) bool) {
	for _, t := range c.timers {
		if !t.done && due(t) {
			t.done = true
			t.ch <- c.now
		}
	}
}

// advanceTo 把时钟推进到 at 并触发到点的定时器。
func (c *fakeClock) advanceTo(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if at.After(c.now) {
		c.now = at
	}
	c.fireLocked(func(t *fakeTimer) bool { return !t.at.After(c.now) })
}

// jump 模拟系统时间被改：当前时间变成 at，等待中的定时器（按单调时钟计时）照样到点。
func (c *fakeClock) jump(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at
	c.fireLocked(func(*fakeTimer) bool { return true })
}

// sleeping 返回对方下一个定时器的时刻。
func (c *fakeClock) sleeping(t *testing.T) time.Time {
	t.Helper()
	select {
	case at := <-c.sleeps:
		return at
	case <-time.After(failsafe):
		t.Fatal("等待定时器超时")
		return time.Time{}
	}
}

// ---- 编造的日历 ----

// trading 是测试日历的默认规则：周末、元旦三天、五一五天、国庆七天休市。
func trading(d civil.Date) bool {
	weekend := d.Weekday() == time.Saturday || d.Weekday() == time.Sunday
	holiday := d.Month == time.January && d.Day <= 3 || d.Month == time.May && d.Day <= 5 || d.Month == time.October && d.Day <= 7
	return !weekend && !holiday
}

func genDays(from, to civil.Date, rule func(civil.Date) bool) []*historyv1.CalendarDay {
	var out []*historyv1.CalendarDay
	for d := from; d.Compare(to) <= 0; d = d.AddDays(1) {
		out = append(out, &historyv1.CalendarDay{Date: d.String(), IsTradingDay: rule(d)})
	}
	return out
}

// respondFunc 决定假来源对一次请求的回答。
type respondFunc func(ctx context.Context, start, end civil.Date) ([]*historyv1.CalendarDay, error)

// publishedThrough 模拟来源只公布到 last：返回请求范围内不晚于 last 的每一天。
func publishedThrough(last civil.Date, rule func(civil.Date) bool) respondFunc {
	return func(_ context.Context, start, end civil.Date) ([]*historyv1.CalendarDay, error) {
		if last.Compare(end) < 0 {
			end = last
		}
		return genDays(start, end, rule), nil
	}
}

func failing(err error) respondFunc {
	return func(context.Context, civil.Date, civil.Date) ([]*historyv1.CalendarDay, error) { return nil, err }
}

type sourceCall struct {
	at         time.Time
	start, end civil.Date
	budget     int32
}

type fakeSource struct {
	clock *fakeClock

	mu      sync.Mutex
	respond respondFunc
	calls   []sourceCall
}

func (f *fakeSource) set(r respondFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond = r
}

func (f *fakeSource) log() []sourceCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sourceCall(nil), f.calls...)
}

func (f *fakeSource) ListCalendarDays(ctx context.Context, req *historyv1.ListCalendarDaysRequest) (*historyv1.ListCalendarDaysResponse, error) {
	start, err := parseDate(req.GetStartDate())
	if err != nil {
		return nil, err
	}
	end, err := parseDate(req.GetEndDate())
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.calls = append(f.calls, sourceCall{f.clock.Now(), start, end, req.GetMaxUpstreamRequests()})
	respond := f.respond
	f.mu.Unlock()
	days, err := respond(ctx, start, end)
	if err != nil {
		return nil, err
	}
	return &historyv1.ListCalendarDaysResponse{Days: days, UpstreamRequests: 2}, nil
}

// ---- 环境 ----

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), sub)
}

// env 是沙箱里的真实行情库、假时钟、假来源和一个日历服务。
type env struct {
	st     *store.Store
	market *store.Market
	dir    string
	clk    *fakeClock
	src    *fakeSource
	logs   *logBuffer
	wake   time.Time // 更新协程当前在等的时刻
	tune   func(*Options)

	mu       sync.Mutex
	changes  []time.Time // onChange 被调用的时刻
	onChange error       // onChange 的返回值
}

func newEnv(t *testing.T, at time.Time) *env {
	t.Helper()
	sb := testsandbox.New(t)
	clk := newClock(at)
	e := &env{
		dir: filepath.Join(sb.DataHome, "duohelm"), clk: clk, logs: &logBuffer{},
		src: &fakeSource{clock: clk, respond: publishedThrough(date(2028, time.December, 31), trading)},
	}
	e.openStore(t)
	return e
}

func (e *env) openStore(t *testing.T) {
	t.Helper()
	st, err := store.Open(ctx, e.dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	market, err := st.OpenMarket(ctx)
	if err != nil {
		t.Fatalf("OpenMarket: %v", err)
	}
	e.st, e.market = st, market
}

// open 构造日历服务（读本地日历，不启动更新）。
func (e *env) open(t *testing.T) *Service {
	t.Helper()
	o := Options{Market: e.market, Source: e.src, Clock: e.clk, Logger: slog.New(slog.NewTextHandler(e.logs, nil))}
	if e.tune != nil {
		e.tune(&o)
	}
	svc, err := Open(ctx, o)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { e.close(t, svc) })
	return svc
}

func (e *env) close(t *testing.T, svc *Service) {
	t.Helper()
	cctx, cancel := context.WithTimeout(ctx, failsafe)
	defer cancel()
	if err := svc.Close(cctx); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// start 打开并启动日历服务，返回时第一轮已经处理完。
func (e *env) start(t *testing.T) *Service {
	t.Helper()
	svc := e.open(t)
	err := svc.Start(func(context.Context) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.changes = append(e.changes, e.clk.Now())
		return e.onChange
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e.wake = e.clk.sleeping(t)
	return svc
}

// tick 推进到更新协程在等的时刻，等它处理完这一轮。
func (e *env) tick(t *testing.T) {
	t.Helper()
	e.clk.advanceTo(e.wake)
	e.wake = e.clk.sleeping(t)
}

// runUntil 依次处理不晚于 at 的全部唤醒，再把时钟推进到 at。
func (e *env) runUntil(t *testing.T, at time.Time) {
	t.Helper()
	for !e.wake.After(at) {
		e.tick(t)
	}
	e.clk.advanceTo(at)
}

// nextCall 推进到来源再次被调用，返回与上一次调用的间隔。
func (e *env) nextCall(t *testing.T) time.Duration {
	t.Helper()
	calls := e.src.log()
	for range 1000 {
		e.tick(t)
		if now := e.src.log(); len(now) > len(calls) {
			return now[len(now)-1].at.Sub(calls[len(calls)-1].at)
		}
	}
	t.Fatal("来源没有再被调用")
	return 0
}

func (e *env) changeTimes() []time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]time.Time(nil), e.changes...)
}

func (e *env) setChangeError(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onChange = err
}

// seed 直接写入一份本地日历。
func (e *env) seed(t *testing.T, from, to civil.Date, updatedAt time.Time) {
	t.Helper()
	var days []day
	for d := from; d.Compare(to) <= 0; d = d.AddDays(1) {
		days = append(days, day{d, trading(d)})
	}
	if _, _, err := save(ctx, e.market, days, updatedAt); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func (e *env) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	err := e.market.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (e *env) stored(t *testing.T) *snapshot {
	t.Helper()
	snap, err := load(ctx, e.market.DB())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return snap
}

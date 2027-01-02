package intraday

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

var ctx = context.Background()

// 测试用的交易日：2027-03-01 是周一。
var (
	monday  = civil.Date{Year: 2027, Month: time.March, Day: 1}
	tuesday = monday.AddDays(1)

	symA = mustSymbol("600000.SH")
	symB = mustSymbol("600004.SH")
	symC = mustSymbol("000001.SZ")
)

func mustSymbol(s string) marketdata.Symbol {
	sym, err := marketdata.ParseSymbol(s)
	if err != nil {
		panic(err)
	}
	return sym
}

// manySymbols 返回 n 只编造的沪市股票。
func manySymbols(n int) []marketdata.Symbol {
	var out []marketdata.Symbol
	for i := range n {
		code := []byte("601000")
		code[3], code[4], code[5] = byte('0'+i/100), byte('0'+i/10%10), byte('0'+i%10)
		out = append(out, mustSymbol(string(code)+".SH"))
	}
	return out
}

// clockAt 返回 d 当天的某个北京时间。
func clockAt(d civil.Date, h, m, s int) time.Time {
	return timeOn(d, time.Duration(h)*time.Hour+time.Duration(m)*time.Minute+time.Duration(s)*time.Second)
}

// bj 是周一的某个时刻。
func bj(h, m, s int) time.Time { return clockAt(monday, h, m, s) }

// fakeClock 是可控的时钟。定时器像真实定时器一样按单调时间计时：[fakeClock.advance] 同时推进单调时间与墙上
// 时间并触发到点的定时器；[fakeClock.set] 只改墙上时间、不触发定时器。
type fakeClock struct {
	mu     sync.Mutex
	wall   time.Time
	mono   time.Duration
	timers []*fakeTimer
}

type fakeTimer struct {
	clock *fakeClock
	due   time.Duration
	ch    chan time.Time
	done  bool
}

func newClock(at time.Time) *fakeClock { return &fakeClock{wall: at} }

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

// advance 让时间过去 d，返回到点的定时器数。
func (c *fakeClock) advance(d time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall, c.mono = c.wall.Add(d), c.mono+d
	before := len(c.timers)
	c.fireLocked()
	return before - len(c.timers)
}

// set 只改墙上时间（系统时间被改、机器休眠）。
func (c *fakeClock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = at
}

// fakeCalendar 是可修改的日历：周一到周五是交易日；unknown 非 nil 时查询返回它。
type fakeCalendar struct {
	mu      sync.Mutex
	unknown error
	holiday map[civil.Date]bool
}

func (c *fakeCalendar) IsTradingDay(_ string, d civil.Date) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unknown != nil {
		return false, c.unknown
	}
	w := d.Weekday()
	return w != time.Saturday && w != time.Sunday && !c.holiday[d], nil
}

func (c *fakeCalendar) setUnknown(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unknown = err
}

// fakeUniverse 是可修改的名单。
type fakeUniverse struct {
	mu      sync.Mutex
	snap    universe.Snapshot
	changed chan struct{}
}

func newUniverse(watch ...marketdata.Symbol) *fakeUniverse {
	return &fakeUniverse{snap: universe.Snapshot{IndexReady: true, Watchlist: watch}, changed: make(chan struct{})}
}

func (u *fakeUniverse) Current() (universe.Snapshot, <-chan struct{}) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.snap, u.changed
}

func (u *fakeUniverse) update(snap universe.Snapshot) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.snap = snap
	close(u.changed)
	u.changed = make(chan struct{})
}

// newBars 在沙箱里打开一个真实的行情库。
func newBars(t *testing.T) *barstore.Store {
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

// snapshot 编造一份契约快照：来源时刻与收到时刻都是 at，价格单位 0.0001 元，volume 是当天累计量。
func snapshot(sym marketdata.Symbol, at time.Time, price, volume int64) *realtimev1.Snapshot {
	ns, open := at.UnixNano(), int64(100_000)
	return &realtimev1.Snapshot{
		Symbol: sym.String(), ReceivedAtNs: ns, SourceTimeNs: &ns, LastPriceE4: &price, OpenPriceE4: &open, Volume: volume,
	}
}

// converted 是转换成内核类型的 [snapshot]。
func converted(t *testing.T, sym marketdata.Symbol, at time.Time, price, volume int64) marketdata.Snapshot {
	t.Helper()
	s, err := toSnapshot(sym, snapshot(sym, at, price, volume))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// stored 返回库里一只证券某天的 1 分钟线，键是 "15:04"。
func stored(t *testing.T, bars Bars, sym marketdata.Symbol, d civil.Date) map[string]barstore.MinuteBar {
	t.Helper()
	rows, err := bars.MinuteBars(ctx, barstore.Range{Symbol: sym, From: d, To: d})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]barstore.MinuteBar{}
	for _, r := range rows {
		out[r.Start.In(beijing).Format("15:04")] = r
	}
	return out
}

func minutes(list []time.Time) []string {
	var out []string
	for _, at := range list {
		out = append(out, at.In(beijing).Format("15:04"))
	}
	return out
}

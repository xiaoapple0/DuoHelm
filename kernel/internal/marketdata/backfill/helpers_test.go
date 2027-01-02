package backfill

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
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

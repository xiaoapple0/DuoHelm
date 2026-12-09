package scheduler

import (
	"context"
	"io"
	"log/slog"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
)

// failsafe 只是“测试本身不会永远挂住”的保险：正常路径从不等它，所以不是靠墙钟 sleep 同步。
const failsafe = 20 * time.Second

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
	t.c.signalLocked()
	return was
}

// NewTimer 实现 scheduler.Clock：at 不晚于当前时间时立即到点。
func (c *fakeClock) NewTimer(at time.Time) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: at, ch: make(chan time.Time, 1)}
	if at.After(c.t) {
		t.active = true
		c.timers = append(c.timers, t)
	} else {
		t.ch <- c.t
	}
	c.signalLocked()
	return t
}

// fireDueLocked 按到点顺序触发全部已到点的定时器（持有 c.mu）。
func (c *fakeClock) fireDueLocked() {
	var due []*fakeTimer
	rest := c.timers[:0]
	for _, t := range c.timers {
		switch {
		case !t.active:
		case !t.at.After(c.t):
			due = append(due, t)
		default:
			rest = append(rest, t)
		}
	}
	c.timers = rest
	sort.SliceStable(due, func(i, j int) bool { return due[i].at.Before(due[j].at) })
	for _, t := range due {
		t.active = false
		t.ch <- c.t
	}
	c.signalLocked()
}

func (c *fakeClock) signalLocked() {
	if c.changed != nil {
		close(c.changed)
	}
	c.changed = make(chan struct{})
}

// AdvanceTo 把时钟推进到 t（t 不晚于当前时间则不动）。
func (c *fakeClock) AdvanceTo(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.t) {
		c.t = t
	}
	c.fireDueLocked()
}

// activeTimers 返回尚未到点也未停止的定时器个数。
func (c *fakeClock) activeTimers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if t.active {
			n++
		}
	}
	return n
}

func (c *fakeClock) waitFor(tb testing.TB, what string, cond func() bool) {
	tb.Helper()
	deadline := time.NewTimer(failsafe)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		if c.changed == nil {
			c.changed = make(chan struct{})
		}
		ch := c.changed
		ok := cond()
		c.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			tb.Fatalf("等待超时：%s", what)
		}
	}
}

// WaitTimerAt 阻塞到存在一个触发时刻恰为 at 的有效定时器：即引擎已经在等这个时刻（没有它就推进时钟会丢失触发）。
func (c *fakeClock) WaitTimerAt(tb testing.TB, at time.Time) {
	tb.Helper()
	c.waitFor(tb, "定时器 "+at.String(), func() bool {
		for _, t := range c.timers {
			if t.active && t.at.Equal(at) {
				return true
			}
		}
		return false
	})
}

// WaitNoTimers 阻塞到没有任何有效定时器。
func (c *fakeClock) WaitNoTimers(tb testing.TB) {
	tb.Helper()
	c.waitFor(tb, "所有定时器停止", func() bool {
		for _, t := range c.timers {
			if t.active {
				return false
			}
		}
		return true
	})
}

// sh 返回 Asia/Shanghai 的时刻。
func sh(t *testing.T, y int, m time.Month, d, h, mi, s int) time.Time {
	t.Helper()
	return time.Date(y, m, d, h, mi, s, 0, shanghai(t))
}

// 2023-11-15（周三）是 baseNs 所在的上海自然日；09:30 触发。
func wedAt(t *testing.T, h, mi, s int) time.Time { return sh(t, 2023, 11, 15, h, mi, s) }

// dayAt 返回 2023-11-15 之后第 n 天（可为负）的 h:mi:00（上海）。
func dayAt(t *testing.T, n, h, mi int) time.Time {
	return time.Date(2023, 11, 15+n, h, mi, 0, 0, shanghai(t))
}

// 2023 全年的模拟日历（11-15 周三）。
func yearCal(t *testing.T) Calendar {
	return weekdayCal(t, date(2023, 1, 1), date(2023, 12, 31))
}

// busClock 是事件总线的时钟：Publish 在持锁时调用 Now，所以可在其中观察“发布那一刻”的引擎状态。
type busClock struct {
	c    *fakeClock
	mu   sync.Mutex
	hook func()
}

func (b *busClock) Now() time.Time {
	b.mu.Lock()
	h := b.hook
	b.mu.Unlock()
	if h != nil {
		h()
	}
	return b.c.Now()
}

func (b *busClock) onPublish(h func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hook = h
}

// engineEnv 是带引擎的测试环境。
type engineEnv struct {
	*env
	busClk *busClock
	reg    *Registry
	bus    *eventbus.Bus
	sub    *eventbus.Subscription
	eng    *Engine
	opt    Options
}

// newEngineEnv 构造（不启动）引擎；mod 可在构造前修改 Options。日历默认是 2023 全年的 WeekdayCalendar。
func newEngineEnv(t *testing.T, mod func(*Options)) *engineEnv {
	t.Helper()
	e := newEnv(t)
	bc := &busClock{c: e.clk}
	ee := &engineEnv{env: e, busClk: bc, reg: NewRegistry(), bus: eventbus.New(eventbus.Options{Clock: bc})}
	t.Cleanup(ee.bus.Close)
	ee.sub = ee.bus.Subscribe("scheduler", 1024)
	ee.opt = Options{
		Store: e.s, Registry: ee.reg, Calendar: yearCal(t), Bus: ee.bus, Clock: e.clk,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if mod != nil {
		mod(&ee.opt)
	}
	ee.eng = ee.newEngine(t)
	return ee
}

func (ee *engineEnv) newEngine(t *testing.T) *Engine {
	t.Helper()
	eng, err := NewEngine(ee.opt)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng
}

// start 启动 ee.eng 并注册清理（Stop）。
func (ee *engineEnv) start(t *testing.T) {
	t.Helper()
	if err := ee.eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), failsafe)
		defer cancel()
		if err := ee.eng.Stop(ctx); err != nil {
			t.Errorf("清理 Stop: %v", err)
		}
	})
}

func (ee *engineEnv) upsert(t *testing.T, tasks ...Task) {
	t.Helper()
	for _, task := range tasks {
		if err := ee.s.Upsert(context.Background(), task); err != nil {
			t.Fatalf("Upsert %s: %v", task.ID, err)
		}
	}
}

// gotEvent 是收到的一条事件。
type gotEvent struct {
	Topic string
	RunEvent
}

// next 取下一条事件；缓冲里没有时阻塞到有为止（failsafe 兜底）。
func (ee *engineEnv) next(t *testing.T) gotEvent {
	t.Helper()
	select {
	case ev, ok := <-ee.sub.C():
		if !ok {
			t.Fatal("订阅已关闭")
		}
		re, ok := ev.Payload.(RunEvent)
		if !ok {
			t.Fatalf("Payload 类型 %T，期望 RunEvent", ev.Payload)
		}
		return gotEvent{Topic: ev.Topic, RunEvent: re}
	case <-time.After(failsafe):
		t.Fatal("等待事件超时")
		return gotEvent{}
	}
}

// expect 取下一条事件并要求 topic、task 与 status 匹配。
func (ee *engineEnv) expect(t *testing.T, topic, taskID string, status RunStatus) gotEvent {
	t.Helper()
	ev := ee.next(t)
	if ev.Topic != topic || ev.TaskID != taskID || ev.Status != status {
		t.Fatalf("事件 = %+v，期望 %s / %s / %s", ev, topic, taskID, status)
	}
	return ev
}

// noMoreEvents 要求订阅缓冲里此刻没有未读事件。
func (ee *engineEnv) noMoreEvents(t *testing.T) {
	t.Helper()
	select {
	case ev := <-ee.sub.C():
		t.Fatalf("不应再有事件，收到 %+v", ev)
	default:
	}
}

func (ee *engineEnv) runs(t *testing.T, taskID string) []Run {
	t.Helper()
	rs, err := ee.s.ListRuns(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// recorder 记录 handler 调用。
type recorder struct {
	mu    sync.Mutex
	infos []RunInfo
}

func (r *recorder) add(info RunInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.infos = append(r.infos, info)
}

func (r *recorder) all() []RunInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]RunInfo(nil), r.infos...)
}

// register 注册名为 name 的回调。
func (ee *engineEnv) register(t *testing.T, name string, fn HandlerFunc) {
	t.Helper()
	if err := ee.reg.RegisterHandler(name, fn); err != nil {
		t.Fatal(err)
	}
}

// okHandler 注册一个记录调用并成功返回的 h1。
func (ee *engineEnv) okHandler(t *testing.T) *recorder {
	t.Helper()
	rec := &recorder{}
	ee.register(t, "h1", func(_ context.Context, info RunInfo) error { rec.add(info); return nil })
	return rec
}

// blockingHandler 注册一个收到调用后通知 entered 并阻塞到 release 关闭的 h1；ignoreCtx 为 false 时 ctx 取消也会返回。
func (ee *engineEnv) blockingHandler(t *testing.T, ignoreCtx bool) (entered chan RunInfo, release chan struct{}) {
	t.Helper()
	entered = make(chan RunInfo, 16)
	release = make(chan struct{})
	ee.register(t, "h1", func(ctx context.Context, info RunInfo) error {
		entered <- info
		if ignoreCtx {
			<-release
			return nil
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	})
	return entered, release
}

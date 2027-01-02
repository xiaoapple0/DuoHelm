package scheduler

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// swapCalendar 是内容可以在运行中替换、并记录每次查询的日历。
type swapCalendar struct {
	mu    sync.Mutex
	cur   Calendar
	asked []calendarQuery
}

type calendarQuery struct {
	exchange string
	date     civil.Date
}

// takeQueries 返回上次调用以来的查询并清空。
func (s *swapCalendar) takeQueries() []calendarQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.asked
	s.asked = nil
	return out
}

func (s *swapCalendar) set(c Calendar) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = c
}

func (s *swapCalendar) IsTradingDay(exchange string, d civil.Date) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, calendarQuery{exchange, d})
	return s.cur.IsTradingDay(exchange, d)
}

// setSilently 只改当前时间、不送出任何定时器：用来构造“已到点但触发循环还没处理”。
func (c *fakeClock) setSilently(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func (ee *engineEnv) reload(t *testing.T) {
	t.Helper()
	if err := ee.eng.Reload(context.Background()); err != nil {
		t.Fatalf("Reload: %v", err)
	}
}

// reloadAndWait 调用 Reload 并等触发循环为 at 换上新的定时器；调用前循环须已在等某个定时器。Reload 只是唤醒循环，
// WaitTimerAt 又会匹配到重载前的旧定时器：循环换好之前就用 setSilently 改时间，它新建的定时器会立即到点，
// 抢在测试的下一步之前按旧日历处理掉触发。
func (ee *engineEnv) reloadAndWait(t *testing.T, at time.Time) {
	t.Helper()
	ee.clk.mu.Lock()
	old := slices.Clone(ee.clk.timers)
	ee.clk.mu.Unlock()
	ee.reload(t)
	ee.clk.waitFor(t, "Reload 之后的定时器 "+at.String(), func() bool {
		return slices.ContainsFunc(ee.clk.timers, func(tm *fakeTimer) bool {
			return tm.active && tm.at.Equal(at) && !slices.Contains(old, tm)
		})
	})
}

func (ee *engineEnv) planned() map[string]Occurrence {
	ee.eng.mu.Lock()
	defer ee.eng.mu.Unlock()
	out := map[string]Occurrence{}
	for id, p := range ee.eng.plans {
		out[id] = p.next
	}
	return out
}

// 日历由缺失变为可用后，Reload 使当天任务正常运行；交易日改为节假日后不再触发。
func TestReloadAppliesNewCalendar(t *testing.T) {
	cal := &swapCalendar{cur: WeekdayCalendar{}} // 不覆盖任何日期
	ee := newEngineEnv(t, func(o *Options) { o.Calendar = cal })
	rec := ee.okHandler(t)
	ee.upsert(t, t1Task())
	ee.start(t)
	wed, thu, fri := dayAt(t, 0, 9, 30), dayAt(t, 1, 9, 30), dayAt(t, 2, 9, 30)
	ee.clk.WaitTimerAt(t, wed)

	cal.set(yearCal(t))
	ee.reload(t)
	ee.clk.WaitTimerAt(t, wed)
	ee.clk.AdvanceTo(wed)
	ee.expect(t, TopicRunStarted, "t1", RunRunning)
	ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
	ee.clk.WaitTimerAt(t, thu)

	// 周四改为节假日。
	cal.set(FixedCalendar{"XSHG": {date(2023, 11, 15): true, date(2023, 11, 17): true}})
	ee.reload(t)
	ee.clk.WaitTimerAt(t, fri)
	ee.clk.AdvanceTo(thu)
	ee.clk.AdvanceTo(fri)
	ee.expect(t, TopicRunStarted, "t1", RunRunning)
	ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
	ee.noMoreEvents(t)
	if runs := ee.runs(t, "t1"); len(runs) != 2 || len(rec.all()) != 2 {
		t.Fatalf("应只在周三与周五运行：runs=%+v", runs)
	}
}

// 已到点未处理的触发在 Reload 后不丢失、不重复；日历没变时计划不变。
func TestReloadKeepsDueOccurrence(t *testing.T) {
	cal := &swapCalendar{cur: yearCal(t)}
	ee := newEngineEnv(t, func(o *Options) { o.Calendar = cal })
	rec := ee.okHandler(t)
	once := taskNamed("once", "h1")
	once.Trigger = Once{At: dayAt(t, 0, 9, 30)}
	ee.upsert(t, t1Task(), once)
	ee.start(t)
	wed, thu, fri := dayAt(t, 0, 9, 30), dayAt(t, 1, 9, 30), dayAt(t, 2, 9, 30)
	ee.clk.WaitTimerAt(t, wed)

	before := ee.planned()
	ee.reloadAndWait(t, wed)
	after := ee.planned()
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("计划 = %v / %v", before, after)
	}
	for id, occ := range before {
		if !after[id].At.Equal(occ.At) || after[id].CalendarErr != nil {
			t.Errorf("%s: 日历没变，计划应不变：%v → %v", id, occ, after[id])
		}
	}

	ee.clk.setSilently(wed.Add(time.Second))
	ee.reload(t)
	finished := map[string]bool{}
	for range 4 { // 两个任务各一对 started / finished，可能交错
		if ev := ee.next(t); ev.Topic == TopicRunFinished && ev.Status == RunSucceeded {
			finished[ev.TaskID] = true
		}
	}
	if !finished["once"] || !finished["t1"] {
		t.Fatalf("两个到点的任务都应成功运行：%v", finished)
	}
	ee.clk.WaitTimerAt(t, thu)
	ee.reloadAndWait(t, thu) // 处理完再 Reload：不能把刚跑过的这次重新排上
	ee.noMoreEvents(t)
	for _, id := range []string{"once", "t1"} {
		if runs := ee.runs(t, id); len(runs) != 1 || runs[0].ScheduledForNs != wed.UnixNano() || runs[0].Status != RunSucceeded {
			t.Fatalf("%s 应恰好运行一次：%+v", id, runs)
		}
	}
	if len(rec.all()) != 2 {
		t.Fatalf("handler 调用 = %+v", rec.all())
	}

	// 到点但还没处理时，日历把当天改成了节假日：不触发，直接排到下一个交易日。
	ee.clk.setSilently(thu.Add(time.Second))
	cal.set(FixedCalendar{"XSHG": {date(2023, 11, 15): true, date(2023, 11, 17): true}})
	ee.reload(t)
	ee.clk.WaitTimerAt(t, fri)
	ee.noMoreEvents(t)
	if runs := ee.runs(t, "t1"); len(runs) != 1 {
		t.Fatalf("节假日不应有记录：%+v", runs)
	}
}

// 并发的 Reload 串行执行：先读到旧任务列表的一方不能后写、覆盖掉新任务。
func TestReloadSerialized(t *testing.T) {
	ee := newEngineEnv(t, nil)
	ee.upsert(t, t1Task())
	ee.start(t)

	var calls atomic.Int32
	listed, release := make(chan struct{}), make(chan struct{})
	ee.eng.reloadListed = func() {
		if calls.Add(1) == 1 {
			close(listed)
			<-release
		}
	}
	done := make(chan error, 2)
	go func() { done <- ee.eng.Reload(context.Background()) }()
	<-listed
	ee.upsert(t, taskNamed("t2", "h1"))
	go func() { done <- ee.eng.Reload(context.Background()) }()

	finished := 0
	select { // 没有串行化时第二个 Reload 会在这里先完成
	case err := <-done:
		finished++
		if err != nil {
			t.Error(err)
		}
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	for ; finished < 2; finished++ {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(failsafe):
			t.Fatal("Reload 没有返回")
		}
	}
	if got := ee.planned(); len(got) != 2 {
		t.Fatalf("两个任务都应在计划里：%v", got)
	}
}

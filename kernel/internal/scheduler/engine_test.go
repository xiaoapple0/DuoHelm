package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

// 每天（交易日）09:30 触发的任务。
func t1Task() Task { return tradingTask("XSHG", tod(9, 30, 0)) }

func taskNamed(id, handler string) Task {
	t := t1Task()
	t.ID, t.Handler = id, handler
	return t
}

// 交易日触发、周末不触发：三个交易日各跑一次，之后直接等下周一（周六、周日没有定时器，也没有记录）。
func TestEngineFiresOnTradingDaysOnly(t *testing.T) {
	ee := newEngineEnv(t, nil)
	rec := ee.okHandler(t)
	ee.upsert(t, t1Task())
	ee.start(t)

	for i := 0; i <= 2; i++ { // 周三、周四、周五
		at := dayAt(t, i, 9, 30)
		ee.clk.WaitTimerAt(t, at)
		ee.clk.AdvanceTo(at)
		st := ee.expect(t, TopicRunStarted, "t1", RunRunning)
		fin := ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
		if !st.ScheduledFor.Equal(at) || !fin.ScheduledFor.Equal(at) {
			t.Fatalf("ScheduledFor = %v / %v，期望 %v", st.ScheduledFor, fin.ScheduledFor, at)
		}
		if st.RunID != fin.RunID || !hex32.MatchString(st.RunID) || st.Reason != "" || fin.Reason != "" {
			t.Fatalf("started=%+v finished=%+v", st, fin)
		}
	}
	// 周六 / 周日不是交易日：下一个定时器直接是下周一。
	mon := dayAt(t, 5, 9, 30)
	ee.clk.WaitTimerAt(t, mon)
	ee.clk.AdvanceTo(mon)
	ee.expect(t, TopicRunStarted, "t1", RunRunning)
	ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
	ee.clk.WaitTimerAt(t, dayAt(t, 6, 9, 30))

	runs := ee.runs(t, "t1")
	want := []time.Time{dayAt(t, 0, 9, 30), dayAt(t, 1, 9, 30), dayAt(t, 2, 9, 30), mon}
	if len(runs) != len(want) {
		t.Fatalf("运行记录 %d 条，期望 %d：%+v", len(runs), len(want), runs)
	}
	ids := map[string]bool{}
	for i, r := range runs {
		if r.ScheduledForNs != want[i].UnixNano() || r.Status != RunSucceeded || r.Reason != "" || r.StartedAtNs == nil || r.FinishedAtNs == nil {
			t.Errorf("runs[%d] = %+v", i, r)
		}
		if !hex32.MatchString(r.RunID) || ids[r.RunID] {
			t.Errorf("run_id %q 不是 32 位小写十六进制或重复", r.RunID)
		}
		ids[r.RunID] = true
	}
	if got := rec.all(); len(got) != 4 || got[0].TaskID != "t1" || !got[0].ScheduledFor.Equal(want[0]) || got[0].RunID != runs[0].RunID {
		t.Fatalf("handler 调用 = %+v", got)
	}
	ee.noMoreEvents(t)
}

// 日历范围外：每个自然日都在 At 时刻记一条 skipped / calendar_unavailable，不调用 handler，且每天之间引擎仍挂着下一个定时器。
func TestEngineCalendarOutOfRangeSkipsEveryDay(t *testing.T) {
	ee := newEngineEnv(t, func(o *Options) { o.Calendar = weekdayCal(t, date(2023, 11, 13), date(2023, 11, 17)) })
	rec := ee.okHandler(t)
	ee.upsert(t, t1Task())
	ee.start(t)

	for i := 0; i <= 2; i++ { // 周三至周五在范围内：正常运行
		at := dayAt(t, i, 9, 30)
		ee.clk.WaitTimerAt(t, at)
		ee.clk.AdvanceTo(at)
		ee.expect(t, TopicRunStarted, "t1", RunRunning)
		ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
	}
	for i := 3; i <= 6; i++ { // 周六、周日、周一、周二：范围外，逐日各一条
		at := dayAt(t, i, 9, 30)
		ee.clk.WaitTimerAt(t, at) // 不静默：引擎在等这一天
		ee.clk.AdvanceTo(at)
		ev := ee.expect(t, TopicRunSkipped, "t1", RunSkipped)
		if ev.Reason != ReasonCalendarUnavailable || !ev.ScheduledFor.Equal(at) || !hex32.MatchString(ev.RunID) {
			t.Fatalf("事件 = %+v", ev)
		}
	}
	// 一次跳过 3 天（周三至周五）：每个触发时刻各一条，按时间顺序。
	ee.clk.WaitTimerAt(t, dayAt(t, 7, 9, 30))
	ee.clk.AdvanceTo(dayAt(t, 9, 9, 30))
	for i := 7; i <= 9; i++ {
		ev := ee.expect(t, TopicRunSkipped, "t1", RunSkipped)
		if !ev.ScheduledFor.Equal(dayAt(t, i, 9, 30)) {
			t.Fatalf("第 %d 天的 ScheduledFor = %v", i, ev.ScheduledFor)
		}
	}
	ee.clk.WaitTimerAt(t, dayAt(t, 10, 9, 30))

	runs := ee.runs(t, "t1")
	if len(runs) != 3+7 {
		t.Fatalf("运行记录 %d 条，期望 10", len(runs))
	}
	for i, r := range runs[3:] {
		if r.Status != RunSkipped || r.Reason != ReasonCalendarUnavailable || r.StartedAtNs != nil || r.FinishedAtNs == nil ||
			r.ScheduledForNs != dayAt(t, 3+i, 9, 30).UnixNano() {
			t.Errorf("runs[%d] = %+v", 3+i, r)
		}
	}
	if n := len(rec.all()); n != 3 {
		t.Fatalf("handler 被调用 %d 次，期望只有范围内的 3 次", n)
	}
	ee.noMoreEvents(t)
}

// syncBuffer 是可并发写入与读取的日志缓冲。
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// 排计划时日历出错的触发，到点时再查一次日历（不调用 Reload）。
func TestEngineRechecksCalendarAtFire(t *testing.T) {
	// 引擎按 planned 排好周三 09:30 的计划后返回；之后用 cal.set 换掉日历。
	setup := func(t *testing.T, planned Calendar, mod func(*Options)) (*engineEnv, *swapCalendar, *recorder) {
		t.Helper()
		cal := &swapCalendar{cur: planned}
		ee := newEngineEnv(t, func(o *Options) {
			o.Calendar = cal
			if mod != nil {
				mod(o)
			}
		})
		rec := ee.okHandler(t)
		ee.upsert(t, t1Task())
		ee.start(t)
		ee.clk.WaitTimerAt(t, dayAt(t, 0, 9, 30))
		cal.takeQueries()
		return ee, cal, rec
	}
	missing := WeekdayCalendar{} // 不覆盖任何日期
	wedHoliday := FixedCalendar{"XSHG": {date(2023, 11, 16): true, date(2023, 11, 17): true}}
	wedDate := date(2023, 11, 15)
	askedWed := func(qs []calendarQuery) []string {
		var exchanges []string
		for _, q := range qs {
			if q.date == wedDate {
				exchanges = append(exchanges, q.exchange)
			}
		}
		return exchanges
	}
	// fireWed 推进到周三并等引擎处理完（换上周四的定时器时，本次触发的记录已经写入）。
	fireWed := func(t *testing.T, ee *engineEnv) {
		t.Helper()
		ee.clk.AdvanceTo(dayAt(t, 0, 9, 30))
		ee.clk.WaitTimerAt(t, dayAt(t, 1, 9, 30))
	}
	wantOneRun := func(t *testing.T, ee *engineEnv, status RunStatus, reason string) {
		t.Helper()
		runs := ee.runs(t, "t1")
		if len(runs) != 1 || runs[0].ScheduledForNs != dayAt(t, 0, 9, 30).UnixNano() {
			t.Fatalf("周三应恰有一条记录：%+v", runs)
		}
		// running 会在 handler 返回后变为终态，所以成功的情形由事件确认。
		if status != RunSucceeded && (runs[0].Status != status || runs[0].Reason != reason) {
			t.Fatalf("记录 = %+v，期望 %s / %q", runs[0], status, reason)
		}
		if status == RunSucceeded {
			if runs[0].Status != RunRunning && runs[0].Status != RunSucceeded {
				t.Fatalf("记录 = %+v，期望已开始运行", runs[0])
			}
			ee.expect(t, TopicRunStarted, "t1", RunRunning)
			ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
		}
	}

	t.Run("交易日运行一次", func(t *testing.T) {
		ee, cal, rec := setup(t, missing, nil)
		cal.set(yearCal(t))
		fireWed(t, ee)
		wantOneRun(t, ee, RunSucceeded, "")
		ee.noMoreEvents(t)
		if len(rec.all()) != 1 {
			t.Fatalf("handler 调用 = %+v", rec.all())
		}
	})
	t.Run("休市不留记录，下一个交易日照常运行", func(t *testing.T) {
		ee, cal, rec := setup(t, missing, nil)
		cal.set(wedHoliday)
		fireWed(t, ee)
		if runs := ee.runs(t, "t1"); len(runs) != 0 {
			t.Fatalf("休市日不应有记录：%+v", runs)
		}
		ee.noMoreEvents(t)
		if len(rec.all()) != 0 {
			t.Fatalf("休市日不应调用 handler：%+v", rec.all())
		}
		ee.clk.AdvanceTo(dayAt(t, 1, 9, 30))
		ee.expect(t, TopicRunStarted, "t1", RunRunning)
		ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
		if runs := ee.runs(t, "t1"); len(runs) != 1 || runs[0].ScheduledForNs != dayAt(t, 1, 9, 30).UnixNano() {
			t.Fatalf("只应有周四的记录：%+v", runs)
		}
	})
	t.Run("复查确认交易日后放行检查仍生效", func(t *testing.T) {
		gate := &fakeGate{deny: true, reason: "global_pause"}
		ee, cal, rec := setup(t, missing, func(o *Options) { o.Gate = gate })
		cal.set(yearCal(t))
		fireWed(t, ee)
		wantOneRun(t, ee, RunSkipped, "gate_denied: global_pause")
		if len(rec.all()) != 0 {
			t.Fatalf("Gate 拒绝时不得运行：%+v", rec.all())
		}
	})
	t.Run("任务已停用时不查日历", func(t *testing.T) {
		ee, cal, _ := setup(t, missing, nil)
		off := t1Task()
		off.Enabled = false
		ee.upsert(t, off) // 不 Reload：计划里仍是启用的任务
		cal.set(wedHoliday)
		fireWed(t, ee)
		wantOneRun(t, ee, RunSkipped, ReasonTaskDisabled)
		if got := askedWed(cal.takeQueries()); len(got) != 0 {
			t.Fatalf("停用的任务不应复查日历，查了 %v", got)
		}
	})
	t.Run("触发器改了而没有Reload时按计划里的交易所查", func(t *testing.T) {
		ee, cal, _ := setup(t, missing, nil)
		moved := t1Task()
		moved.Trigger = TradingDayAt{Exchange: "XSHE", At: tod(14, 0, 0)}
		ee.upsert(t, moved)
		cal.set(FixedCalendar{"XSHG": {wedDate: true, date(2023, 11, 16): true}, "XSHE": {}})
		fireWed(t, ee)
		wantOneRun(t, ee, RunSucceeded, "")
		if got := askedWed(cal.takeQueries()); len(got) != 1 || got[0] != "XSHG" {
			t.Fatalf("周三应只按 XSHG 复查一次，查了 %v", got)
		}
	})
	t.Run("复查仍出错时记跳过且日志是这次的错误", func(t *testing.T) {
		var logs syncBuffer
		ee, cal, rec := setup(t, missing, func(o *Options) { o.Logger = slog.New(slog.NewTextHandler(&logs, nil)) })
		cal.set(FixedCalendar{}) // 换一种错误：未列出交易所
		fireWed(t, ee)
		wantOneRun(t, ee, RunSkipped, ReasonCalendarUnavailable)
		if !strings.Contains(logs.String(), "未列出交易所") {
			t.Fatalf("日志应带复查得到的错误：%s", logs.String())
		}
		if len(rec.all()) != 0 {
			t.Fatalf("日历未知时不得运行：%+v", rec.all())
		}
	})
	t.Run("计划没有日历错误时不复查", func(t *testing.T) {
		ee, cal, _ := setup(t, yearCal(t), nil)
		cal.set(missing)
		fireWed(t, ee)
		wantOneRun(t, ee, RunSucceeded, "")
		if got := askedWed(cal.takeQueries()); len(got) != 0 {
			t.Fatalf("不应复查日历，查了 %v", got)
		}
	})
}

type fakeGate struct {
	mu     sync.Mutex
	deny   bool
	reason string
	panics bool
	seen   []Task
}

func (g *fakeGate) Allow(_ context.Context, task Task) (bool, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seen = append(g.seen, task)
	if g.panics {
		panic("gate 坏了")
	}
	return !g.deny, g.reason
}

// 放行检查：拒绝时记 skipped（带原因）且不调用 handler；放行后恢复；Gate panic 按拒绝处理。
func TestEngineGateDeniesAndAllows(t *testing.T) {
	gate := &fakeGate{}
	ee := newEngineEnv(t, func(o *Options) { o.Gate = gate })
	rec := ee.okHandler(t)
	ee.upsert(t, t1Task())
	ee.start(t)

	steps := []struct {
		deny   bool
		panics bool
		reason string
		want   string // 空表示放行
	}{
		{true, false, "global_pause", "gate_denied: global_pause"},
		{true, false, "", "gate_denied"},
		{false, true, "", "gate_denied: gate_panic"},
		{false, false, "", ""},
	}
	days := []int{0, 1, 2, 5} // 周三、周四、周五、下周一
	for i, s := range steps {
		gate.mu.Lock()
		gate.deny, gate.reason, gate.panics = s.deny, s.reason, s.panics
		gate.mu.Unlock()
		at := dayAt(t, days[i], 9, 30)
		ee.clk.WaitTimerAt(t, at)
		ee.clk.AdvanceTo(at)
		if s.want == "" {
			ee.expect(t, TopicRunStarted, "t1", RunRunning)
			ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
			continue
		}
		if ev := ee.expect(t, TopicRunSkipped, "t1", RunSkipped); ev.Reason != s.want {
			t.Fatalf("步骤 %d：reason = %q，期望 %q", i, ev.Reason, s.want)
		}
	}
	if n := len(rec.all()); n != 1 {
		t.Fatalf("handler 被调用 %d 次，期望只有放行的那 1 次", n)
	}
	for i, r := range ee.runs(t, "t1")[:3] {
		if r.Status != RunSkipped || r.StartedAtNs != nil {
			t.Errorf("runs[%d] = %+v", i, r)
		}
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if len(gate.seen) != 4 || gate.seen[0].ID != "t1" || gate.seen[0].Handler != "h1" {
		t.Fatalf("Gate 收到的任务 = %+v", gate.seen)
	}
}

// 同任务不重叠：上一轮仍在运行时到点记 skipped / previous_still_running；结束后（收到 finished 事件即可）下一轮正常运行。
func TestEngineNoOverlapForSameTask(t *testing.T) {
	ee := newEngineEnv(t, func(o *Options) { o.DefaultTimeout = 72 * time.Hour })
	entered, release := ee.blockingHandler(t, false)
	ee.upsert(t, t1Task())
	ee.start(t)

	wed := dayAt(t, 0, 9, 30)
	ee.clk.WaitTimerAt(t, wed)
	ee.clk.AdvanceTo(wed)
	first := ee.expect(t, TopicRunStarted, "t1", RunRunning)
	<-entered

	thu := dayAt(t, 1, 9, 30)
	ee.clk.WaitTimerAt(t, thu)
	ee.clk.AdvanceTo(thu)
	sk := ee.expect(t, TopicRunSkipped, "t1", RunSkipped)
	if sk.Reason != ReasonPreviousStillRunning || !sk.ScheduledFor.Equal(thu) || sk.RunID == first.RunID {
		t.Fatalf("skipped = %+v", sk)
	}
	if r, err := ee.s.GetRun(context.Background(), first.RunID); err != nil || r.Status != RunRunning {
		t.Fatalf("第一轮应仍是 running：%+v %v", r, err)
	}

	// finished 事件发布的那一刻登记必须已清除：同任务的新触发马上就能运行（先清除登记、后发事件）。
	busyAtPublish := make(chan bool, 4)
	ee.busClk.onPublish(func() {
		ee.eng.mu.Lock()
		_, busy := ee.eng.inflight["t1"]
		ee.eng.mu.Unlock()
		busyAtPublish <- busy
	})
	close(release)
	ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
	if busy := <-busyAtPublish; busy {
		t.Fatal("finished 事件发布时，t1 仍登记为运行中")
	}
	ee.busClk.onPublish(nil)

	fri := dayAt(t, 2, 9, 30)
	ee.clk.WaitTimerAt(t, fri)
	ee.clk.AdvanceTo(fri)
	ee.expect(t, TopicRunStarted, "t1", RunRunning)
	<-entered // 第三轮的 handler 也立即返回（release 已关闭）
	if ev := ee.expect(t, TopicRunFinished, "t1", RunSucceeded); !ev.ScheduledFor.Equal(fri) {
		t.Fatalf("finished = %+v", ev)
	}
}

// handler 超时（默认 5 分钟与任务级覆盖）：到点由注入时钟的定时器取消 ctx，记 failed / handler_timeout，不靠墙钟。
func TestEngineHandlerTimeout(t *testing.T) {
	cases := []struct {
		name    string
		mod     func(*Options)
		timeout time.Duration
	}{
		{"默认5分钟", nil, 5 * time.Minute},
		{"任务级覆盖", func(o *Options) {
			o.TaskTimeout = func(task Task) time.Duration {
				if task.ID == "t1" {
					return 90 * time.Second
				}
				return 0
			}
		}, 90 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ee := newEngineEnv(t, c.mod)
			ctxErr := make(chan error, 1)
			ee.register(t, "h1", func(ctx context.Context, _ RunInfo) error {
				<-ctx.Done()
				ctxErr <- context.Cause(ctx)
				return ctx.Err()
			})
			ee.upsert(t, t1Task())
			ee.start(t)

			wed := dayAt(t, 0, 9, 30)
			ee.clk.WaitTimerAt(t, wed)
			ee.clk.AdvanceTo(wed)
			ee.expect(t, TopicRunStarted, "t1", RunRunning)
			// 差 1ns 不超时（超时定时器仍在等）。
			ee.clk.WaitTimerAt(t, wed.Add(c.timeout))
			ee.clk.AdvanceTo(wed.Add(c.timeout - time.Nanosecond))
			ee.noMoreEvents(t)
			ee.clk.AdvanceTo(wed.Add(c.timeout))
			fin := ee.expect(t, TopicRunFinished, "t1", RunFailed)
			if !strings.HasPrefix(fin.Reason, ReasonHandlerTimeout) || !strings.Contains(fin.Reason, c.timeout.String()) {
				t.Fatalf("reason = %q", fin.Reason)
			}
			if cause := <-ctxErr; cause == nil || !strings.HasPrefix(cause.Error(), ReasonHandlerTimeout) {
				t.Fatalf("handler 的 ctx 取消原因 = %v", cause)
			}
			if r, err := ee.s.GetRun(context.Background(), fin.RunID); err != nil || r.Status != RunFailed || r.Reason != fin.Reason {
				t.Fatalf("记录 = %+v %v", r, err)
			}
			ee.clk.WaitTimerAt(t, dayAt(t, 1, 9, 30)) // 之后继续按计划触发
		})
	}
}

// handler 忽略 ctx 时：超时即记 failed，但登记保留到它真正返回，期间新的触发仍是 previous_still_running。
func TestEngineHandlerIgnoringContextKeepsTaskBusy(t *testing.T) {
	ee := newEngineEnv(t, nil)
	entered, release := ee.blockingHandler(t, true)
	ee.upsert(t, t1Task())
	ee.start(t)

	wed := dayAt(t, 0, 9, 30)
	ee.clk.WaitTimerAt(t, wed)
	ee.clk.AdvanceTo(wed)
	ee.expect(t, TopicRunStarted, "t1", RunRunning)
	<-entered
	ee.clk.WaitTimerAt(t, wed.Add(DefaultHandlerTimeout))
	ee.clk.AdvanceTo(wed.Add(DefaultHandlerTimeout))
	ee.expect(t, TopicRunFinished, "t1", RunFailed)

	thu := dayAt(t, 1, 9, 30)
	ee.clk.WaitTimerAt(t, thu)
	ee.clk.AdvanceTo(thu)
	if ev := ee.expect(t, TopicRunSkipped, "t1", RunSkipped); ev.Reason != ReasonPreviousStillRunning {
		t.Fatalf("reason = %q", ev.Reason)
	}
	close(release)
	stopCtx, cancel := context.WithTimeout(context.Background(), failsafe)
	defer cancel()
	if err := ee.eng.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	ee.noMoreEvents(t)
}

// handler panic 记 failed，不影响调度器与其他任务，下一次照常触发。
func TestEngineHandlerPanicIsolated(t *testing.T) {
	ee := newEngineEnv(t, nil)
	var rec recorder
	ee.register(t, "boom", func(context.Context, RunInfo) error { panic("kaboom") })
	ee.register(t, "h1", func(_ context.Context, info RunInfo) error { rec.add(info); return nil })
	ee.upsert(t, taskNamed("t1", "boom"), taskNamed("t2", "h1"))
	ee.start(t)

	for i := 0; i < 2; i++ {
		at := dayAt(t, i, 9, 30)
		ee.clk.WaitTimerAt(t, at)
		ee.clk.AdvanceTo(at)
		got := map[string]gotEvent{}
		for len(got) < 2 {
			ev := ee.next(t)
			if ev.Topic == TopicRunFinished {
				got[ev.TaskID] = ev
			}
		}
		if g := got["t1"]; g.Status != RunFailed || !strings.HasPrefix(g.Reason, ReasonHandlerPanic+": kaboom") {
			t.Fatalf("t1 = %+v", g)
		}
		if g := got["t2"]; g.Status != RunSucceeded {
			t.Fatalf("t2 = %+v", g)
		}
	}
	if n := len(rec.all()); n != 2 {
		t.Fatalf("t2 的 handler 被调用 %d 次，期望 2", n)
	}
}

// handler 错误文本截断到 1 KiB，且在 rune 边界上（多字节字符不会被切成非法 UTF-8）。
func TestEngineTruncatesHandlerError(t *testing.T) {
	cases := map[string]struct {
		msg     string
		wantLen int
	}{
		"全是多字节":     {strings.Repeat("错", 500), 1023},
		"多字节字符跨过上限": {strings.Repeat("a", 1022) + "错错", 1022},
		"恰好1024字节":  {strings.Repeat("a", 1024), 1024},
		"短文本":       {"boom", 4},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ee := newEngineEnv(t, nil)
			ee.register(t, "h1", func(context.Context, RunInfo) error { return errors.New(c.msg) })
			ee.upsert(t, t1Task())
			ee.start(t)
			at := dayAt(t, 0, 9, 30)
			ee.clk.WaitTimerAt(t, at)
			ee.clk.AdvanceTo(at)
			ee.expect(t, TopicRunStarted, "t1", RunRunning)
			fin := ee.expect(t, TopicRunFinished, "t1", RunFailed)
			r, err := ee.s.GetRun(context.Background(), fin.RunID)
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range []string{fin.Reason, r.Reason} {
				if !utf8.ValidString(got) || len(got) != c.wantLen {
					t.Errorf("reason 长 %d 字节（合法 UTF-8=%v），期望 %d", len(got), utf8.ValidString(got), c.wantLen)
				}
			}
		})
	}
}

func TestTruncateReason(t *testing.T) {
	testsandbox.New(t)
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{strings.Repeat("a", 1024), 1024},
		{strings.Repeat("a", 2000), 1024},
		{strings.Repeat("a", 1023) + "错", 1023},
		{strings.Repeat("a", 1021) + "错", 1024},
		{strings.Repeat("a", 5) + "\xff\xfe" + "b", 5 + 3 + 3 + 1}, // 非法字节各被替换为 U+FFFD（ToValidUTF8 把连续非法字节合并为一个）
	}
	cases[5].want = 5 + 3 + 1
	for _, c := range cases {
		got := truncateReason(c.in)
		if !utf8.ValidString(got) || len(got) != c.want {
			t.Errorf("truncateReason(%d 字节) = %d 字节（合法=%v），期望 %d", len(c.in), len(got), utf8.ValidString(got), c.want)
		}
	}
}

// 未注册的 handler fail-closed：记 skipped / handler_not_registered，不运行。
func TestEngineUnregisteredHandlerSkips(t *testing.T) {
	ee := newEngineEnv(t, nil)
	ee.upsert(t, t1Task()) // 没有注册 h1
	ee.start(t)
	at := dayAt(t, 0, 9, 30)
	ee.clk.WaitTimerAt(t, at)
	ee.clk.AdvanceTo(at)
	if ev := ee.expect(t, TopicRunSkipped, "t1", RunSkipped); ev.Reason != ReasonHandlerNotRegistered {
		t.Fatalf("reason = %q", ev.Reason)
	}
}

// 触发时重新读取任务：Upsert 之后没有 Reload，停用的任务仍记 skipped / task_disabled；删除的任务不留记录并退出计划。
func TestEngineChecksEnabledAndExistenceAtFireTime(t *testing.T) {
	ee := newEngineEnv(t, nil)
	rec := ee.okHandler(t)
	dis := t1Task()
	ee.upsert(t, dis, taskNamed("t2", "h1"), taskNamed("t3", "h1"))
	ee.start(t)

	dis.Enabled = false
	ee.upsert(t, dis)
	if err := ee.s.Delete(context.Background(), "t2"); err != nil {
		t.Fatal(err)
	}
	at := dayAt(t, 0, 9, 30)
	ee.clk.WaitTimerAt(t, at)
	ee.clk.AdvanceTo(at)
	// 同一时刻按任务 ID 顺序处理：t1（停用）→ t2（已删除，无事件）→ t3（正常）。
	if ev := ee.expect(t, TopicRunSkipped, "t1", RunSkipped); ev.Reason != ReasonTaskDisabled {
		t.Fatalf("reason = %q", ev.Reason)
	}
	ee.expect(t, TopicRunStarted, "t3", RunRunning)
	ee.expect(t, TopicRunFinished, "t3", RunSucceeded)
	if n := len(ee.runs(t, "t2")); n != 0 {
		t.Fatalf("已删除任务留下 %d 条运行记录", n)
	}
	if n := len(rec.all()); n != 1 || rec.all()[0].TaskID != "t3" {
		t.Fatalf("handler 调用 = %+v", rec.all())
	}
	// 第二天：t2 已退出计划，t1 仍按旧计划到点（仍是 skipped），t3 正常。
	next := dayAt(t, 1, 9, 30)
	ee.clk.WaitTimerAt(t, next)
	ee.clk.AdvanceTo(next)
	ee.expect(t, TopicRunSkipped, "t1", RunSkipped)
	ee.expect(t, TopicRunStarted, "t3", RunRunning)
	ee.expect(t, TopicRunFinished, "t3", RunSucceeded)
	ee.noMoreEvents(t)
}

// Reload 让 Upsert / Delete / 停用在 Start 之后生效；读取失败时保持原计划。
func TestEngineReload(t *testing.T) {
	ee := newEngineEnv(t, nil)
	ee.okHandler(t)
	if err := ee.eng.Reload(context.Background()); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Start 之前 Reload = %v，期望 ErrNotRunning", err)
	}
	ee.start(t)
	if n := ee.clk.activeTimers(); n != 0 {
		t.Fatalf("没有任务时不应有定时器，有 %d 个", n)
	}

	ee.upsert(t, t1Task())
	if err := ee.eng.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	wed := dayAt(t, 0, 9, 30)
	ee.clk.WaitTimerAt(t, wed)

	// 损坏的规格：Reload 失败，原计划保留。
	ee.exec(t, `UPDATE sched_task SET spec = x'00' WHERE id = 't1'`)
	if err := ee.eng.Reload(context.Background()); err == nil {
		t.Fatal("规格损坏时 Reload 应返回错误")
	}
	ee.clk.WaitTimerAt(t, wed)
	ee.upsert(t, t1Task()) // 修复

	// 停用 + Reload：不再有定时器。
	off := t1Task()
	off.Enabled = false
	ee.upsert(t, off)
	if err := ee.eng.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	ee.clk.WaitNoTimers(t)
	ee.clk.AdvanceTo(wed)
	ee.noMoreEvents(t)
	if n := len(ee.runs(t, "t1")); n != 0 {
		t.Fatalf("停用并 Reload 后不应有记录，有 %d 条", n)
	}
}

// Once：到点运行一次，之后不再有定时器。
func TestEngineOnceRunsOnceThenIdles(t *testing.T) {
	ee := newEngineEnv(t, nil)
	rec := ee.okHandler(t)
	at := wedAt(t, 9, 45, 0)
	ee.upsert(t, onceTask(at))
	ee.start(t)
	ee.clk.WaitTimerAt(t, at)
	ee.clk.AdvanceTo(at)
	ee.expect(t, TopicRunStarted, "t1", RunRunning)
	ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
	ee.clk.WaitNoTimers(t)
	ee.clk.AdvanceTo(dayAt(t, 3, 12, 0))
	ee.noMoreEvents(t)
	if n := len(rec.all()); n != 1 {
		t.Fatalf("handler 被调用 %d 次", n)
	}
}

// Stop：之后不再触发（没有定时器、没有新记录）；幂等；Start 只能一次；Stop 之后不能再 Start。
func TestEngineStopPreventsFurtherTriggers(t *testing.T) {
	ee := newEngineEnv(t, nil)
	rec := ee.okHandler(t)
	ee.upsert(t, t1Task())
	ee.start(t)
	wed := dayAt(t, 0, 9, 30)
	ee.clk.WaitTimerAt(t, wed)
	ee.clk.AdvanceTo(wed)
	ee.expect(t, TopicRunStarted, "t1", RunRunning)
	ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
	ee.clk.WaitTimerAt(t, dayAt(t, 1, 9, 30))

	if err := ee.eng.Start(context.Background()); !errors.Is(err, ErrAlreadyStarted) {
		t.Fatalf("第二次 Start = %v", err)
	}
	if err := ee.eng.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if n := ee.clk.activeTimers(); n != 0 {
		t.Fatalf("Stop 之后仍有 %d 个有效定时器", n)
	}
	ee.clk.AdvanceTo(dayAt(t, 10, 12, 0))
	if err := ee.eng.Stop(context.Background()); err != nil {
		t.Fatalf("重复 Stop: %v", err)
	}
	ee.noMoreEvents(t)
	if n := len(rec.all()); n != 1 {
		t.Fatalf("Stop 之后 handler 又被调用：共 %d 次", n)
	}
	if n := len(ee.runs(t, "t1")); n != 1 {
		t.Fatalf("Stop 之后又多了运行记录：共 %d 条", n)
	}
	if err := ee.eng.Start(context.Background()); !errors.Is(err, ErrEngineStopped) {
		t.Fatalf("Stop 之后 Start = %v", err)
	}
	if err := ee.eng.Reload(context.Background()); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Stop 之后 Reload = %v", err)
	}
}

// 未 Start 就 Stop 安全，之后 Start 返回 ErrEngineStopped。
func TestEngineStopBeforeStart(t *testing.T) {
	ee := newEngineEnv(t, nil)
	if err := ee.eng.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := ee.eng.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := ee.eng.Start(context.Background()); !errors.Is(err, ErrEngineStopped) {
		t.Fatalf("Start = %v", err)
	}
}

// Stop 等待运行中的 handler：期限内等不到就取消它们的 ctx 并返回错误；handler 返回后记录照常落盘。
func TestEngineStopWaitsForRunningHandlers(t *testing.T) {
	t.Run("等待期限已到", func(t *testing.T) {
		ee := newEngineEnv(t, func(o *Options) { o.DefaultTimeout = 72 * time.Hour })
		entered, _ := ee.blockingHandler(t, false)
		ee.upsert(t, t1Task())
		if err := ee.eng.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		at := dayAt(t, 0, 9, 30)
		ee.clk.WaitTimerAt(t, at)
		ee.clk.AdvanceTo(at)
		st := ee.expect(t, TopicRunStarted, "t1", RunRunning)
		<-entered

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := ee.eng.Stop(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Stop(已取消的 ctx) = %v，期望包装 context.Canceled", err)
		}
		// handler 的 ctx 被取消，随后记 failed；再次 Stop（期限充足）等到全部结束。
		bg, bgCancel := context.WithTimeout(context.Background(), failsafe)
		defer bgCancel()
		if err := ee.eng.Stop(bg); err != nil {
			t.Fatalf("第二次 Stop: %v", err)
		}
		if r, err := ee.s.GetRun(context.Background(), st.RunID); err != nil || r.Status != RunFailed {
			t.Fatalf("记录 = %+v %v", r, err)
		}
	})
	t.Run("等待期限内handler返回", func(t *testing.T) {
		ee := newEngineEnv(t, func(o *Options) { o.DefaultTimeout = 72 * time.Hour })
		entered, release := ee.blockingHandler(t, true)
		ee.upsert(t, t1Task())
		if err := ee.eng.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		at := dayAt(t, 0, 9, 30)
		ee.clk.WaitTimerAt(t, at)
		ee.clk.AdvanceTo(at)
		st := ee.expect(t, TopicRunStarted, "t1", RunRunning)
		<-entered

		stopped := make(chan error, 1)
		go func() { stopped <- ee.eng.Stop(context.Background()) }()
		// 等引擎进入 stopped（Stop 已开始），此时 handler 还没返回，Stop 不应已经返回。
		deadline := time.Now().Add(failsafe)
		for {
			ee.eng.mu.Lock()
			s := ee.eng.state
			ee.eng.mu.Unlock()
			if s == stateStopped {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("Stop 没有开始")
			}
			runtime.Gosched()
		}
		select {
		case err := <-stopped:
			t.Fatalf("handler 仍在运行时 Stop 就返回了：%v", err)
		default:
		}
		close(release)
		if err := <-stopped; err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if r, err := ee.s.GetRun(context.Background(), st.RunID); err != nil || r.Status != RunSucceeded {
			t.Fatalf("Stop 返回时运行记录应已落盘为 succeeded：%+v %v", r, err)
		}
	})
}

func TestNewEngineValidatesOptions(t *testing.T) {
	ee := newEngineEnv(t, nil)
	good := ee.opt
	cases := map[string]func(*Options){
		"Store":    func(o *Options) { o.Store = nil },
		"Registry": func(o *Options) { o.Registry = nil },
		"Calendar": func(o *Options) { o.Calendar = nil },
		"负超时":      func(o *Options) { o.DefaultTimeout = -time.Second },
	}
	for name, mod := range cases {
		o := good
		mod(&o)
		if _, err := NewEngine(o); err == nil {
			t.Errorf("%s：NewEngine 应返回错误", name)
		}
	}
	if _, err := NewEngine(Options{Store: good.Store, Registry: good.Registry, Calendar: good.Calendar}); err != nil {
		t.Fatalf("只给必填项应可用（默认时钟、放行、无事件总线）: %v", err)
	}
}

// 没有事件总线也能运行。
func TestEngineWithoutBus(t *testing.T) {
	ee := newEngineEnv(t, func(o *Options) { o.Bus = nil })
	ee.okHandler(t)
	ee.upsert(t, t1Task())
	ee.start(t)
	at := dayAt(t, 0, 9, 30)
	ee.clk.WaitTimerAt(t, at)
	ee.clk.AdvanceTo(at)
	ee.clk.WaitTimerAt(t, dayAt(t, 1, 9, 30))
	if err := ee.eng.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	ee.noMoreEvents(t)
	runs := ee.runs(t, "t1")
	if len(runs) != 1 || runs[0].Status != RunSucceeded {
		t.Fatalf("运行记录 = %+v", runs)
	}
}

// Stop 返回之后，即使有触发（内部路径）到点也不会再运行任何 handler：“已停止”的判断与登记在同一把锁内。
func TestEngineRefusesToStartRunAfterStop(t *testing.T) {
	ee := newEngineEnv(t, nil)
	rec := ee.okHandler(t)
	ee.upsert(t, t1Task())
	ee.start(t)
	if err := ee.eng.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	ee.eng.dispatch(context.Background(), t1Task(), Occurrence{At: dayAt(t, 0, 9, 30)})
	ee.noMoreEvents(t)
	if len(rec.all()) != 0 || len(ee.runs(t, "t1")) != 0 {
		t.Fatalf("Stop 之后不应有任何运行或记录：handler=%d 记录=%d", len(rec.all()), len(ee.runs(t, "t1")))
	}
}

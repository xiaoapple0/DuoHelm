package calendar

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

func wantTrading(t *testing.T, s *Service, d civil.Date, want bool) {
	t.Helper()
	for _, exchange := range []string{"sse", "szse"} {
		got, err := s.IsTradingDay(exchange, d)
		if err != nil || got != want {
			t.Errorf("IsTradingDay(%s, %s) = %v, %v，期望 %v", exchange, d, got, err, want)
		}
	}
}

func wantUnknown(t *testing.T, s *Service, d civil.Date) {
	t.Helper()
	if got, err := s.IsTradingDay("sse", d); got || !errors.Is(err, scheduler.ErrOutOfRange) {
		t.Errorf("IsTradingDay(%s) = %v, %v，期望 ErrOutOfRange", d, got, err)
	}
}

func TestIsTradingDay(t *testing.T) {
	e := newEnv(t, testStart)
	wantUnknown(t, e.open(t), date(2027, time.March, 1)) // 本地没有日历

	e.seed(t, date(2027, time.January, 1), date(2027, time.December, 31), testStart)
	s := e.open(t)
	wantTrading(t, s, date(2027, time.March, 1), true) // 周一
	wantTrading(t, s, date(2027, time.March, 6), false)
	wantTrading(t, s, date(2027, time.May, 3), false) // 节假日（周一）
	wantTrading(t, s, date(2027, time.January, 1), false)
	wantTrading(t, s, date(2027, time.December, 31), true)
	wantUnknown(t, s, date(2026, time.December, 31))
	wantUnknown(t, s, date(2028, time.January, 1))
	for _, c := range []struct {
		exchange string
		d        civil.Date
	}{
		{"XSHG", date(2027, time.March, 1)}, {"SSE", date(2027, time.March, 1)}, {"", date(2027, time.March, 1)},
		{"sse", date(2027, time.February, 30)},
	} {
		got, err := s.IsTradingDay(c.exchange, c.d)
		if err == nil || got || errors.Is(err, scheduler.ErrOutOfRange) {
			t.Errorf("IsTradingDay(%q, %s) = %v, %v，期望参数错误", c.exchange, c.d, got, err)
		}
	}
}

func TestCalendarSurvivesReopenOffline(t *testing.T) {
	e := newEnv(t, testStart)
	e.close(t, e.start(t))
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}

	e.openStore(t)
	e.src.set(failing(errors.New("离线")))
	s := e.open(t)
	wantTrading(t, s, date(2027, time.March, 1), true)
	wantTrading(t, s, date(2028, time.May, 2), false)
	st := s.Status()
	if st.State != StateOK || st.First != date(2026, time.January, 1) || st.Last != date(2028, time.December, 31) || !st.LastSuccess.Equal(testStart) {
		t.Errorf("Status = %+v", st)
	}
	if n := len(e.src.log()); n != 1 {
		t.Errorf("重新打开不应访问来源：%d 次调用", n)
	}
}

func TestDamagedCalendarIsUnknownThenReplaced(t *testing.T) {
	for name, corrupt := range map[string]string{
		"缺一天":   `DELETE FROM trading_calendar_day WHERE day = '2027-03-10'`,
		"缺最后一天": `DELETE FROM trading_calendar_day WHERE day = '2027-12-31'`,
		"多一天":   `INSERT INTO trading_calendar_day (day, is_trading) VALUES ('2028-01-01', 0)`,
		"日期不合法": `UPDATE trading_calendar_day SET day = '2027-03-1x' WHERE day = '2027-03-10'`,
		"状态行缺失": `DELETE FROM trading_calendar_state`,
		"范围颠倒":  `UPDATE trading_calendar_state SET last_day = '2026-12-31'`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, testStart)
			e.seed(t, date(2027, time.January, 1), date(2027, time.December, 31), testStart)
			e.exec(t, corrupt)
			s := e.open(t)
			wantUnknown(t, s, date(2027, time.March, 1))
			wantUnknown(t, s, date(2027, time.June, 1))
			if st := s.Status(); st.State != StateMissing || !errors.Is(st.LastError, errDamaged) {
				t.Errorf("Status = %+v", st)
			}
			e.close(t, s)

			s = e.start(t)
			wantTrading(t, s, date(2027, time.March, 1), true)
			if got := e.stored(t); got.first != date(2026, time.January, 1) || got.last != date(2028, time.December, 31) {
				t.Errorf("应整体替换：[%s, %s]", got.first, got.last)
			}
			if e.logs.count("已用新取到的数据整体替换") != 1 || s.Status().LastError != nil {
				t.Errorf("Status = %+v", s.Status())
			}
		})
	}
}

// 读取出错不是损坏：放弃本次更新，不覆盖现有内容。
func TestReadErrorIsNotDamage(t *testing.T) {
	e := newEnv(t, testStart)
	e.exec(t, `ALTER TABLE trading_calendar_state RENAME TO trading_calendar_state_gone`)
	s := e.start(t)
	if st := s.Status(); st.State != StateMissing || st.LastError == nil || errors.Is(st.LastError, errDamaged) {
		t.Errorf("Status = %+v", st)
	}
	if n := len(e.src.log()); n != 0 {
		t.Errorf("读不出本地日历时不知道该从哪天取起：%d 次调用", n)
	}
	e.exec(t, `ALTER TABLE trading_calendar_state_gone RENAME TO trading_calendar_state`)
	e.tick(t)
	wantTrading(t, s, date(2027, time.March, 1), true)
}

func TestSaveFailureKeepsOldCalendar(t *testing.T) {
	e := newEnv(t, testStart)
	e.seed(t, date(2026, time.January, 1), date(2027, time.December, 31), testStart.Add(-48*time.Hour))
	before := e.stored(t)
	e.exec(t, `CREATE TRIGGER boom BEFORE INSERT ON trading_calendar_day WHEN NEW.day = '2028-06-01' BEGIN SELECT RAISE(ABORT, 'boom'); END`)
	s := e.start(t)
	after := e.stored(t)
	if !after.sameContent(before) || !after.updatedAt.Equal(before.updatedAt) {
		t.Errorf("写入中途失败后库变了：[%s, %s] %s", after.first, after.last, after.updatedAt)
	}
	wantTrading(t, s, date(2027, time.March, 1), true)
	wantUnknown(t, s, date(2028, time.March, 1))
	if s.Status().LastError == nil || len(e.changeTimes()) != 0 {
		t.Errorf("Status = %+v, onChange %d 次", s.Status(), len(e.changeTimes()))
	}
	e.exec(t, `DROP TRIGGER boom`)
	if d := e.nextCall(t); d != retryMin {
		t.Errorf("写库失败应按取数失败退避：%s", d)
	}
	wantTrading(t, s, date(2028, time.March, 1), true)
}

func TestMergeCalendar(t *testing.T) {
	t.Run("新数据覆盖旧数据", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.seed(t, date(2026, time.January, 1), date(2027, time.December, 31), testStart.Add(-48*time.Hour))
		e.src.set(publishedThrough(date(2027, time.December, 31), func(d civil.Date) bool {
			return trading(d) && d != date(2027, time.March, 2)
		}))
		s := e.start(t)
		wantTrading(t, s, date(2027, time.March, 2), false)
		if c := e.src.log()[0]; c.start != date(2026, time.January, 1) || c.end != date(2028, time.December, 31) || c.budget != 10 {
			t.Errorf("请求 = %+v", c)
		}
	})
	t.Run("结束日期变早时保留本地多出的日期", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.seed(t, date(2025, time.January, 1), date(2028, time.December, 31), testStart.Add(-48*time.Hour))
		e.src.set(publishedThrough(date(2027, time.December, 31), trading))
		s := e.start(t)
		wantTrading(t, s, date(2028, time.March, 1), true)
		wantTrading(t, s, date(2025, time.March, 3), true) // 比请求范围更早的历史也保留
		if got := e.stored(t); got.first != date(2025, time.January, 1) || got.last != date(2028, time.December, 31) {
			t.Errorf("[%s, %s]", got.first, got.last)
		}
		if e.logs.count("保留本地多出的日期") != 1 {
			t.Error("应记日志")
		}
	})
	t.Run("长期未启动后中间没有断档", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.seed(t, date(2023, time.January, 1), date(2023, time.June, 30), bj(2023, time.March, 1, 10))
		s := e.start(t)
		if c := e.src.log()[0]; c.start != date(2023, time.July, 1) {
			t.Errorf("应从本地最后一天的次日取起：%s", c.start)
		}
		if got := e.stored(t); got.first != date(2023, time.January, 1) || got.last != date(2028, time.December, 31) {
			t.Errorf("[%s, %s]", got.first, got.last)
		}
		wantTrading(t, s, date(2024, time.March, 1), true)
	})
	t.Run("断档时不写入", func(t *testing.T) {
		first := date(2026, time.January, 1)
		old := &snapshot{first: first, last: first, days: map[civil.Date]bool{first: false}}
		if _, err := merge(old, []day{{date(2026, time.January, 3), false}}, testStart); err == nil {
			t.Error("应返回错误")
		}
	})
}

// mutate 返回在完整的回答（来源已公布到 2028 年底）上做改动的回答。
func mutate(change func([]*historyv1.CalendarDay) []*historyv1.CalendarDay) respondFunc {
	return func(_ context.Context, start, end civil.Date) ([]*historyv1.CalendarDay, error) {
		return change(genDays(start, end, trading)), nil
	}
}

func indexOf(days []*historyv1.CalendarDay, d civil.Date) int {
	return slices.IndexFunc(days, func(c *historyv1.CalendarDay) bool { return c.Date == d.String() })
}

// setDays 改写 [from, to] 内每一天的结论。
func setDays(from, to civil.Date, rule func(civil.Date) bool) func([]*historyv1.CalendarDay) []*historyv1.CalendarDay {
	return func(days []*historyv1.CalendarDay) []*historyv1.CalendarDay {
		for _, c := range days {
			if d, err := parseDate(c.Date); err == nil && d.Compare(from) >= 0 && d.Compare(to) <= 0 {
				c.IsTradingDay = rule(d)
			}
		}
		return days
	}
}

// drop 删掉 [from, to]。
func drop(from, to civil.Date) func([]*historyv1.CalendarDay) []*historyv1.CalendarDay {
	return func(days []*historyv1.CalendarDay) []*historyv1.CalendarDay {
		return slices.Delete(days, indexOf(days, from), indexOf(days, to)+1)
	}
}

func always(v bool) func(civil.Date) bool { return func(civil.Date) bool { return v } }

func weekdaysOnly(d civil.Date) bool {
	return d.Weekday() != time.Saturday && d.Weekday() != time.Sunday
}

func TestRejectsInvalidCalendar(t *testing.T) {
	y26a, y26z := date(2026, time.January, 1), date(2026, time.December, 31)
	today := date(2027, time.March, 1)
	cases := map[string]func([]*historyv1.CalendarDay) []*historyv1.CalendarDay{
		"空结果": func([]*historyv1.CalendarDay) []*historyv1.CalendarDay { return nil },
		"不含今天": func(d []*historyv1.CalendarDay) []*historyv1.CalendarDay {
			return d[:indexOf(d, today)]
		},
		"没从请求的开始日起": drop(y26a, y26a),
		"中间缺日期":     drop(date(2026, time.June, 10), date(2026, time.June, 10)),
		"今年周末为交易日":  setDays(date(2027, time.March, 6), date(2027, time.March, 6), always(true)),
		"去年只按周末填充":  setDays(y26a, y26z, weekdaysOnly),
		"去年整年休市":    setDays(y26a, y26z, always(false)),
	}
	// 整份格式问题，不管出在哪一年都整份拒绝。
	for name, at := range map[string]civil.Date{"今年": date(2027, time.March, 10), "明年": date(2028, time.March, 10)} {
		replace := func(text string) func([]*historyv1.CalendarDay) []*historyv1.CalendarDay {
			return func(d []*historyv1.CalendarDay) []*historyv1.CalendarDay {
				d[indexOf(d, at)].Date = text
				return d
			}
		}
		cases[name+"非法日期"] = replace(at.String()[:8] + "99")
		cases[name+"非标准写法"] = replace(at.String()[:5] + "3-10")
		cases[name+"重复日期"] = replace(at.AddDays(-1).String())
		cases[name+"顺序错误"] = replace(at.AddDays(-5).String())
		cases[name+"早于请求范围"] = replace("2025-12-31")
		cases[name+"晚于请求范围"] = replace("2029-01-01")
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, testStart)
			e.seed(t, y26a, date(2027, time.December, 31), testStart.Add(-48*time.Hour))
			before := e.stored(t)
			e.src.set(mutate(change))
			s := e.start(t)
			if s.Status().LastError == nil {
				t.Fatalf("应整份拒绝，Status = %+v", s.Status())
			}
			if after := e.stored(t); !after.sameContent(before) || !after.updatedAt.Equal(before.updatedAt) {
				t.Errorf("旧日历应保持不变：[%s, %s]", after.first, after.last)
			}
			wantTrading(t, s, today, true)
			wantUnknown(t, s, date(2028, time.March, 1))
			if len(e.changeTimes()) != 0 {
				t.Error("不应调用 onChange")
			}
		})
	}

	// 完整年份的工作日休市天数：5 与 40 天通过，4 与 41 天拒绝。
	for closed, ok := range map[int]bool{4: false, 5: true, 40: true, 41: false} {
		var days []*historyv1.CalendarDay
		left := closed
		for d := y26a; d.Compare(y26z) <= 0; d = d.AddDays(1) {
			open := weekdaysOnly(d)
			if open && left > 0 {
				open, left = false, left-1
			}
			days = append(days, &historyv1.CalendarDay{Date: d.String(), IsTradingDay: open})
		}
		if _, _, err := validate(days, y26a, date(2027, time.December, 31), date(2026, time.March, 2)); (err == nil) != ok {
			t.Errorf("休市 %d 天: err = %v", closed, err)
		}
	}
}

func TestUnpublishedNextYearIsDropped(t *testing.T) {
	first, final := date(2028, time.January, 1), date(2028, time.December, 31)
	for name, change := range map[string]func([]*historyv1.CalendarDay) []*historyv1.CalendarDay{
		"明年全部为 0":    setDays(first, final, always(false)),
		"明年全部为 1":    setDays(first, final, always(true)),
		"明年只按周末填充":   setDays(first, final, weekdaysOnly),
		"明年某个周末为交易日": setDays(date(2028, time.March, 4), date(2028, time.March, 4), always(true)),
		"明年开头缺日期":    drop(first, date(2028, time.January, 3)),
		"明年中间缺日期":    drop(date(2028, time.June, 1), date(2028, time.June, 1)),
		"明年末尾缺日期":    drop(final, final),
		"今年没到年底":     drop(date(2027, time.December, 31), date(2027, time.December, 31)),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, testStart) // 本地没有日历
			e.src.set(mutate(change))
			s := e.start(t)
			wantTrading(t, s, date(2027, time.March, 1), true)
			wantUnknown(t, s, date(2028, time.March, 1))
			wantUnknown(t, s, first)
			if st := s.Status(); st.State != StateOK || st.LastError != nil {
				t.Errorf("丢弃明年算取数成功：%+v", st)
			}
			if e.logs.count("丢弃明年的交易日历") != 1 || len(e.changeTimes()) != 1 {
				t.Errorf("丢弃日志 %d 次，onChange %d 次", e.logs.count("丢弃明年的交易日历"), len(e.changeTimes()))
			}
		})
	}
	t.Run("本地已有明年日历时不删除它", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.seed(t, date(2026, time.January, 1), final, testStart.Add(-48*time.Hour))
		e.src.set(mutate(setDays(first, final, always(false))))
		s := e.start(t)
		wantTrading(t, s, date(2028, time.March, 1), true)
	})
	t.Run("没有返回明年是正常情况", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.src.set(publishedThrough(date(2027, time.December, 31), trading))
		s := e.start(t)
		wantUnknown(t, s, first)
		if e.logs.count("丢弃明年") != 0 || s.Status().LastError != nil {
			t.Errorf("Status = %+v", s.Status())
		}
	})
}

// 真实引擎配合本地保存的日历：节假日不触发，缺失日期记 calendar_unavailable，两者都不调用 handler。
func TestEngineWithStoredCalendar(t *testing.T) {
	e := newEnv(t, testStart)
	mon, tue, wed, thu := date(2027, time.March, 1), date(2027, time.March, 2), date(2027, time.March, 3), date(2027, time.March, 4)
	if _, _, err := save(ctx, e.market, []day{{mon, true}, {tue, false}, {wed, true}}, testStart); err != nil {
		t.Fatal(err)
	}
	cal := e.open(t)

	clk := newClock(bj(2027, time.March, 1, 8))
	tasks := scheduler.NewStore(e.st, audit.New(e.st, nil), clk)
	if err := tasks.Upsert(ctx, scheduler.Task{
		ID: "daily", Handler: "probe", Enabled: true, Misfire: scheduler.MisfireSkip{},
		Trigger: scheduler.TradingDayAt{Exchange: "sse", At: civil.TimeOfDay{Hour: 9}},
	}); err != nil {
		t.Fatal(err)
	}
	ran := make(chan civil.Date, 8)
	registry := scheduler.NewRegistry()
	if err := registry.RegisterHandler("probe", func(_ context.Context, info scheduler.RunInfo) error {
		ran <- civil.DateOf(info.ScheduledFor)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(eventbus.Options{})
	t.Cleanup(bus.Close)
	sub := bus.Subscribe("scheduler", 64)
	eng, err := scheduler.NewEngine(scheduler.Options{
		Store: tasks, Registry: registry, Calendar: cal, Bus: bus, Clock: clk,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(ctx, failsafe)
		defer cancel()
		if err := eng.Stop(sctx); err != nil {
			t.Error(err)
		}
	})
	expect := func(topic string) {
		t.Helper()
		select {
		case ev := <-sub.C():
			if ev.Topic != topic {
				t.Fatalf("事件 = %+v，期望 %s", ev, topic)
			}
		case <-time.After(failsafe):
			t.Fatalf("没有等到 %s", topic)
		}
	}
	// wait 跳过 handler 的超时定时器，返回触发循环在等的 09:00 时刻。
	wait := func(want civil.Date) time.Time {
		t.Helper()
		for {
			if at := clk.sleeping(t); at.Hour() == 9 && at.Minute() == 0 {
				if civil.DateOf(at) != want {
					t.Fatalf("下一次触发在 %s，期望 %s", civil.DateOf(at), want)
				}
				return at
			}
		}
	}

	at := wait(mon)
	for _, next := range []civil.Date{wed, thu} { // 周二是节假日，直接跳过
		clk.advanceTo(at)
		expect(scheduler.TopicRunStarted)
		expect(scheduler.TopicRunFinished)
		at = wait(next)
	}
	clk.advanceTo(at)
	expect(scheduler.TopicRunSkipped) // 周四超出日历范围

	runs, err := tasks.ListRuns(ctx, "daily")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 || runs[2].Status != scheduler.RunSkipped || runs[2].Reason != scheduler.ReasonCalendarUnavailable {
		t.Fatalf("运行记录 = %+v", runs)
	}
	if got := []civil.Date{<-ran, <-ran}; !slices.Equal(got, []civil.Date{mon, wed}) || len(ran) != 0 {
		t.Errorf("handler 调用日期 = %v，另有 %d 次", got, len(ran))
	}
}

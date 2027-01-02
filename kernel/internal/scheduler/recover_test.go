package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func (ee *engineEnv) startAt(t *testing.T, at time.Time) {
	t.Helper()
	ee.clk.AdvanceTo(at)
	ee.start(t)
}

func withRunUntil(task Task, deadline [3]int) Task {
	task.Misfire = MisfireRunUntil{Deadline: tod(deadline[0], deadline[1], deadline[2])}
	return task
}

// 重启时先再次 Ensure 再启动：内容没变就不刷新写入时间，停机期间错过的触发仍补跑一次。
func TestRecoverAfterEnsureUnchanged(t *testing.T) {
	ee := newEngineEnv(t, nil)
	rec := ee.okHandler(t)
	task := withRunUntil(t1Task(), [3]int{15, 0, 0})
	ensure := func() {
		t.Helper()
		if err := ee.s.Ensure(context.Background(), task); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
	}
	ensure()                             // 周三 06:13 首次登记
	ee.clk.AdvanceTo(dayAt(t, 0, 10, 0)) // 停机期间错过 09:30
	ensure()
	ee.start(t)

	if runs := ee.runs(t, "t1"); len(runs) != 1 || runs[0].ScheduledForNs != dayAt(t, 0, 9, 30).UnixNano() {
		t.Fatalf("错过的触发应补跑一次：%+v", runs)
	}
	ee.expect(t, TopicRunStarted, "t1", RunRunning)
	ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
	if len(rec.all()) != 1 {
		t.Fatalf("handler 调用 = %+v", rec.all())
	}
}

// 启动时遗留的 running 记录改为 failed / kernel_restarted，并发布 finished；其他状态的记录不动。
func TestRecoverMarksLeftoverRunningFailed(t *testing.T) {
	ee := newEngineEnv(t, nil)
	ee.okHandler(t)
	ee.upsert(t, t1Task(), taskNamed("t2", "h1"))
	ctx := context.Background()
	for _, r := range []Run{
		{RunID: "r-run1", TaskID: "t1", ScheduledForNs: 1, StartedAtNs: i64(10), Status: RunRunning},
		{RunID: "r-run2", TaskID: "t2", ScheduledForNs: 2, StartedAtNs: i64(11), Status: RunRunning},
		{RunID: "r-ok", TaskID: "t1", ScheduledForNs: 3, StartedAtNs: i64(12), FinishedAtNs: i64(13), Status: RunSucceeded},
		{RunID: "r-skip", TaskID: "t1", ScheduledForNs: 4, FinishedAtNs: i64(14), Status: RunSkipped, Reason: "x"},
	} {
		if err := ee.s.InsertRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	ee.start(t)

	for _, id := range []string{"r-run1", "r-run2"} {
		r, err := ee.s.GetRun(ctx, id)
		if err != nil || r.Status != RunFailed || r.Reason != ReasonKernelRestarted || r.FinishedAtNs == nil || *r.FinishedAtNs != ee.clk.Now().UnixNano() || *r.StartedAtNs == 0 {
			t.Fatalf("%s = %+v %v", id, r, err)
		}
	}
	if r, _ := ee.s.GetRun(ctx, "r-ok"); r.Status != RunSucceeded {
		t.Fatalf("r-ok = %+v", r)
	}
	if r, _ := ee.s.GetRun(ctx, "r-skip"); r.Status != RunSkipped || r.Reason != "x" {
		t.Fatalf("r-skip = %+v", r)
	}
	// 两条 finished 事件（按 scheduled_for 升序：t1 在前）。
	a := ee.expect(t, TopicRunFinished, "t1", RunFailed)
	b := ee.expect(t, TopicRunFinished, "t2", RunFailed)
	if a.RunID != "r-run1" || b.RunID != "r-run2" || a.Reason != ReasonKernelRestarted {
		t.Fatalf("事件 %+v %+v", a, b)
	}
}

// 重启补偿：错过的最近一次触发按 Misfire 策略补跑或记 missed。
func TestRecoverMisfirePolicies(t *testing.T) {
	type want struct {
		topics []string // 期望依次收到的事件 Topic（含补跑的 started / finished）
		status RunStatus
		reason string
		ran    bool
	}
	cases := []struct {
		name string
		task Task
		now  func(t *testing.T) time.Time // 启动时刻（任务在 06:13 创建，周三 09:30 的触发发生在停机期间）
		want want
		last int // 被处理的触发所在天（相对周三）
	}{
		{"MisfireSkip记missed", t1Task(), func(t *testing.T) time.Time { return dayAt(t, 0, 10, 0) },
			want{[]string{TopicRunMissed}, RunMissed, ReasonMisfireSkip, false}, 0},
		{"RunUntil截止前补跑", withRunUntil(t1Task(), [3]int{15, 0, 0}), func(t *testing.T) time.Time { return dayAt(t, 0, 14, 59) },
			want{[]string{TopicRunStarted, TopicRunFinished}, RunSucceeded, "", true}, 0},
		{"RunUntil截止前1秒补跑", withRunUntil(t1Task(), [3]int{15, 0, 0}), func(t *testing.T) time.Time { return wedAt(t, 14, 59, 59) },
			want{[]string{TopicRunStarted, TopicRunFinished}, RunSucceeded, "", true}, 0},
		{"RunUntil恰在截止时刻记missed", withRunUntil(t1Task(), [3]int{15, 0, 0}), func(t *testing.T) time.Time { return wedAt(t, 15, 0, 0) },
			want{[]string{TopicRunMissed}, RunMissed, ReasonMisfireDeadlinePassed, false}, 0},
		{"RunUntil截止后记missed", withRunUntil(t1Task(), [3]int{15, 0, 0}), func(t *testing.T) time.Time { return wedAt(t, 20, 0, 0) },
			want{[]string{TopicRunMissed}, RunMissed, ReasonMisfireDeadlinePassed, false}, 0},
		{"只处理最近一次：停机三天", t1Task(), func(t *testing.T) time.Time { return dayAt(t, 2, 10, 0) },
			want{[]string{TopicRunMissed}, RunMissed, ReasonMisfireSkip, false}, 2},
		{"周末恢复：最近一次是周五，截止已过", withRunUntil(t1Task(), [3]int{15, 0, 0}), func(t *testing.T) time.Time { return dayAt(t, 4, 10, 0) },
			want{[]string{TopicRunMissed}, RunMissed, ReasonMisfireDeadlinePassed, false}, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ee := newEngineEnv(t, nil)
			rec := ee.okHandler(t)
			ee.upsert(t, c.task)
			ee.startAt(t, c.now(t))

			missedAt := dayAt(t, c.last, 9, 30)
			var last gotEvent
			for _, topic := range c.want.topics {
				last = ee.next(t)
				if last.Topic != topic || last.TaskID != "t1" || !last.ScheduledFor.Equal(missedAt) {
					t.Fatalf("事件 = %+v，期望 %s @ %v", last, topic, missedAt)
				}
			}
			if last.Status != c.want.status || last.Reason != c.want.reason {
				t.Fatalf("最后事件 = %+v", last)
			}
			runs := ee.runs(t, "t1")
			if len(runs) != 1 || runs[0].ScheduledForNs != missedAt.UnixNano() || runs[0].Status != c.want.status || runs[0].Reason != c.want.reason {
				t.Fatalf("运行记录 = %+v", runs)
			}
			if (len(rec.all()) == 1) != c.want.ran || len(rec.all()) > 1 {
				t.Fatalf("handler 调用 = %+v，期望 ran=%v", rec.all(), c.want.ran)
			}
			if c.want.ran && !rec.all()[0].ScheduledFor.Equal(missedAt) {
				t.Fatalf("补跑的 ScheduledFor = %v，期望 %v", rec.all()[0].ScheduledFor, missedAt)
			}
			ee.noMoreEvents(t)
		})
	}
}

// 恢复路径的其他边界：已有记录不重复、任务创建之后才算错过、日历不可用不补跑、停用任务不处理、Gate 仍然生效、
// 之后的触发照常进行。
func TestRecoverSkipsAndGuards(t *testing.T) {
	ctx := context.Background()
	t.Run("该触发时刻已有记录：什么都不做", func(t *testing.T) {
		ee := newEngineEnv(t, nil)
		rec := ee.okHandler(t)
		ee.upsert(t, withRunUntil(t1Task(), [3]int{15, 0, 0}))
		if err := ee.s.InsertRun(ctx, Run{RunID: "r-old", TaskID: "t1", ScheduledForNs: dayAt(t, 0, 9, 30).UnixNano(), FinishedAtNs: i64(1), Status: RunSkipped, Reason: "x"}); err != nil {
			t.Fatal(err)
		}
		ee.startAt(t, dayAt(t, 0, 10, 0))
		ee.noMoreEvents(t)
		if len(rec.all()) != 0 || len(ee.runs(t, "t1")) != 1 {
			t.Fatalf("不应补跑：handler=%d 记录=%d", len(rec.all()), len(ee.runs(t, "t1")))
		}
	})
	t.Run("任务创建在触发时刻之后：不算错过", func(t *testing.T) {
		ee := newEngineEnv(t, nil)
		rec := ee.okHandler(t)
		ee.clk.AdvanceTo(dayAt(t, 0, 10, 0))
		ee.upsert(t, withRunUntil(t1Task(), [3]int{15, 0, 0})) // updated_at = 10:00 > 09:30
		ee.start(t)
		ee.noMoreEvents(t)
		if len(rec.all()) != 0 || len(ee.runs(t, "t1")) != 0 {
			t.Fatalf("不应补跑或记录")
		}
	})
	t.Run("任务写入时刻恰等于触发时刻：算错过", func(t *testing.T) {
		ee := newEngineEnv(t, nil)
		ee.okHandler(t)
		ee.clk.AdvanceTo(dayAt(t, 0, 9, 30))
		ee.upsert(t, t1Task()) // updated_at == 09:30:00
		ee.clk.AdvanceTo(dayAt(t, 0, 10, 0))
		ee.start(t)
		ee.expect(t, TopicRunMissed, "t1", RunMissed)
	})
	// 日历不可用优先于 Misfire 策略：三种策略/时刻下都记 skipped / calendar_unavailable，而不是 missed，也不补跑。
	// MisfireSkip 与“截止已过”的用例不经过 dispatch，只有恢复阶段自己的日历检查才能给出这个结果。
	for _, c := range []struct {
		name string
		task Task
		now  func(t *testing.T) time.Time
	}{
		{"MisfireSkip", t1Task(), func(t *testing.T) time.Time { return dayAt(t, 3, 10, 0) }},
		{"RunUntil截止前", withRunUntil(t1Task(), [3]int{15, 0, 0}), func(t *testing.T) time.Time { return dayAt(t, 3, 10, 0) }},
		{"RunUntil截止后", withRunUntil(t1Task(), [3]int{15, 0, 0}), func(t *testing.T) time.Time { return dayAt(t, 3, 20, 0) }},
	} {
		t.Run("日历不可用：记skipped不记missed不补跑/"+c.name, func(t *testing.T) {
			ee := newEngineEnv(t, func(o *Options) { o.Calendar = weekdayCal(t, date(2023, 11, 13), date(2023, 11, 17)) })
			rec := ee.okHandler(t)
			ee.upsert(t, c.task)
			ee.startAt(t, c.now(t)) // 周六：Prev 是周六 09:30，日历范围外
			ev := ee.expect(t, TopicRunSkipped, "t1", RunSkipped)
			if ev.Reason != ReasonCalendarUnavailable || !ev.ScheduledFor.Equal(dayAt(t, 3, 9, 30)) {
				t.Fatalf("事件 = %+v", ev)
			}
			if len(rec.all()) != 0 {
				t.Fatal("日历不可用时不得补跑")
			}
			ee.noMoreEvents(t)
		})
	}
	t.Run("停用的任务不处理", func(t *testing.T) {
		ee := newEngineEnv(t, nil)
		rec := ee.okHandler(t)
		off := t1Task()
		off.Enabled = false
		ee.upsert(t, off)
		ee.startAt(t, dayAt(t, 0, 10, 0))
		ee.noMoreEvents(t)
		if len(rec.all()) != 0 || len(ee.runs(t, "t1")) != 0 {
			t.Fatal("停用任务不应产生记录")
		}
	})
	t.Run("补跑也要经过Gate", func(t *testing.T) {
		gate := &fakeGate{deny: true, reason: "global_pause"}
		ee := newEngineEnv(t, func(o *Options) { o.Gate = gate })
		rec := ee.okHandler(t)
		ee.upsert(t, withRunUntil(t1Task(), [3]int{15, 0, 0}))
		ee.startAt(t, dayAt(t, 0, 10, 0))
		if ev := ee.expect(t, TopicRunSkipped, "t1", RunSkipped); ev.Reason != "gate_denied: global_pause" {
			t.Fatalf("reason = %q", ev.Reason)
		}
		if len(rec.all()) != 0 {
			t.Fatal("Gate 拒绝时不得补跑")
		}
	})
	t.Run("补跑之后下一次照常触发", func(t *testing.T) {
		ee := newEngineEnv(t, nil)
		rec := ee.okHandler(t)
		ee.upsert(t, withRunUntil(t1Task(), [3]int{15, 0, 0}))
		ee.startAt(t, dayAt(t, 0, 10, 0))
		ee.expect(t, TopicRunStarted, "t1", RunRunning)
		ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
		thu := dayAt(t, 1, 9, 30)
		ee.clk.WaitTimerAt(t, thu)
		ee.clk.AdvanceTo(thu)
		ee.expect(t, TopicRunStarted, "t1", RunRunning)
		ee.expect(t, TopicRunFinished, "t1", RunSucceeded)
		if n := len(rec.all()); n != 2 {
			t.Fatalf("handler 共 %d 次，期望 2", n)
		}
	})
	t.Run("Once错过", func(t *testing.T) {
		ee := newEngineEnv(t, nil)
		rec := ee.okHandler(t)
		ee.upsert(t, onceTask(wedAt(t, 9, 45, 0)))
		ee.startAt(t, wedAt(t, 10, 0, 0))
		ev := ee.expect(t, TopicRunMissed, "t1", RunMissed)
		if ev.Reason != ReasonMisfireSkip || len(rec.all()) != 0 {
			t.Fatalf("事件 = %+v", ev)
		}
		ee.clk.WaitNoTimers(t)
	})
}

// 读取任务失败（规格损坏）时 Start 返回错误，引擎不再可用，且没有任何 handler 被调用。
func TestStartFailsClosedOnCorruptTask(t *testing.T) {
	ee := newEngineEnv(t, nil)
	rec := ee.okHandler(t)
	ee.upsert(t, t1Task())
	ee.exec(t, `UPDATE sched_task SET spec = x'00' WHERE id = 't1'`)
	err := ee.eng.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "t1") {
		t.Fatalf("Start = %v，期望带任务 ID 的错误", err)
	}
	if err := ee.eng.Start(context.Background()); !errors.Is(err, ErrEngineStopped) {
		t.Fatalf("失败后再次 Start = %v，期望 ErrEngineStopped", err)
	}
	if err := ee.eng.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rec.all()) != 0 || ee.clk.activeTimers() != 0 {
		t.Fatal("失败的 Start 不应留下运行或定时器")
	}
}

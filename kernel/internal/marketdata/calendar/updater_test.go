package calendar

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

var errPluginStarting = fmt.Errorf("%w: 插件还没启动好", history.ErrUnavailable)

func TestFirstUpdateRetriesUntilAvailable(t *testing.T) {
	e := newEnv(t, testStart)
	e.src.set(failing(errPluginStarting))
	s := e.start(t)
	wantUnknown(t, s, date(2027, time.March, 1))
	if d := e.nextCall(t); d != 10*time.Second {
		t.Errorf("第一次重试间隔 %s", d)
	}
	e.src.set(publishedThrough(date(2028, time.December, 31), trading))
	if d := e.nextCall(t); d != 20*time.Second {
		t.Errorf("第二次重试间隔 %s", d)
	}
	wantTrading(t, s, date(2027, time.March, 1), true)
	if st := s.Status(); st.State != StateOK || st.LastError != nil || len(e.changeTimes()) != 1 {
		t.Errorf("Status = %+v, onChange %d 次", st, len(e.changeTimes()))
	}
}

func TestUpdateSchedule(t *testing.T) {
	delays := func(t *testing.T, e *env, want ...time.Duration) {
		t.Helper()
		for i, w := range want {
			if got := e.nextCall(t); got != w {
				t.Errorf("第 %d 个间隔 = %s，期望 %s", i+1, got, w)
			}
		}
	}
	const sec = time.Second
	t.Run("取数失败从 10 秒起加倍，最长 30 分钟", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.src.set(failing(errPluginStarting))
		e.start(t)
		delays(t, e, 10*sec, 20*sec, 40*sec, 80*sec, 160*sec, 320*sec, 640*sec, 1280*sec, 30*time.Minute, 30*time.Minute)
		// 成功后退避归零。
		e.src.set(publishedThrough(date(2028, time.December, 31), trading))
		delays(t, e, 30*time.Minute)
		e.src.set(failing(errPluginStarting))
		delays(t, e, 24*time.Hour, 10*sec)
	})
	t.Run("整份拒绝算失败", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.src.set(publishedThrough(date(2027, time.February, 28), trading))
		e.start(t)
		delays(t, e, 10*sec, 20*sec)
	})
	t.Run("丢弃明年算成功", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.src.set(mutate(setDays(date(2028, time.January, 1), date(2028, time.December, 31), always(false))))
		e.start(t)
		delays(t, e, 24*time.Hour, 24*time.Hour)
		if n := e.logs.count("丢弃明年的交易日历"); n != 3 {
			t.Errorf("每天记一次丢弃日志，实际 %d 次", n)
		}
	})
	t.Run("达到每日上限等到恢复时间", func(t *testing.T) {
		e := newEnv(t, testStart)
		reset := testStart.Add(5*time.Hour + 30*time.Minute)
		e.src.set(failing(&history.DailyLimitError{Reset: reset}))
		e.start(t)
		delays(t, e, reset.Sub(testStart))
	})
	for name, err := range map[string]error{"插件违反用法": history.ErrBadUsage, "请求不合法": history.ErrInvalidRequest} {
		t.Run(name+"时 24 小时后再试", func(t *testing.T) {
			e := newEnv(t, testStart)
			e.src.set(failing(err))
			e.start(t)
			delays(t, e, 24*time.Hour)
		})
	}
	t.Run("入口关闭时结束协程", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.src.set(failing(history.ErrClosed))
		s := e.open(t)
		if err := s.Start(func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
		select {
		case <-s.done:
		case <-time.After(failsafe):
			t.Fatal("协程没有结束")
		}
	})
	t.Run("24 小时内重启不重复取", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.close(t, e.start(t))
		e.clk.advanceTo(testStart.Add(23 * time.Hour))
		for len(e.clk.sleeps) > 0 {
			<-e.clk.sleeps
		}
		e.start(t)
		if n := len(e.src.log()); n != 1 {
			t.Fatalf("重启后立即取数了：%d 次", n)
		}
		delays(t, e, 24*time.Hour)
	})
	t.Run("上次成功时间晚于当前时间时立即取", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.seed(t, date(2026, time.January, 1), date(2028, time.December, 31), testStart.Add(72*time.Hour))
		e.start(t)
		if n := len(e.src.log()); n != 1 {
			t.Errorf("%d 次调用", n)
		}
	})
	t.Run("本地日历不含明天时启动立即取，之后每小时一次", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.seed(t, date(2026, time.January, 1), date(2027, time.March, 1), testStart.Add(-time.Minute))
		e.src.set(publishedThrough(date(2027, time.March, 1), trading))
		e.start(t)
		if n := len(e.src.log()); n != 1 {
			t.Fatalf("%d 次调用", n)
		}
		delays(t, e, time.Hour, time.Hour)
	})
	t.Run("等待重试时系统时间被调回，立即重试", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.src.set(failing(history.ErrBadUsage))
		e.start(t)
		e.clk.jump(testStart.Add(-240 * time.Hour))
		e.wake = e.clk.sleeping(t)
		if n := len(e.src.log()); n != 2 {
			t.Errorf("%d 次调用", n)
		}
	})
}

func TestCalendarAlerts(t *testing.T) {
	const expiring, missing, recovered = "交易日历即将到期", "交易日历缺失", "交易日历恢复正常"
	count := func(t *testing.T, e *env, wantExpiring, wantMissing, wantRecovered int) {
		t.Helper()
		if a, b, c := e.logs.count(expiring), e.logs.count(missing), e.logs.count(recovered); a != wantExpiring || b != wantMissing || c != wantRecovered {
			t.Errorf("%s：即将到期 %d（期望 %d），缺失 %d（期望 %d），恢复 %d（期望 %d）",
				e.clk.Now().Format(time.DateTime), a, wantExpiring, b, wantMissing, c, wantRecovered)
		}
	}
	e := newEnv(t, bj(2027, time.December, 16, 10)) // 距 12-31 还有 15 天
	e.src.set(publishedThrough(date(2027, time.December, 31), trading))
	s := e.start(t)
	count(t, e, 0, 0, 0)
	if s.Status().State != StateOK {
		t.Errorf("Status = %+v", s.Status())
	}
	e.runUntil(t, bj(2027, time.December, 17, 2)) // 第 14 天
	count(t, e, 1, 0, 0)
	if s.Status().State != StateExpiring {
		t.Errorf("Status = %+v", s.Status())
	}
	e.runUntil(t, bj(2027, time.December, 17, 23))
	count(t, e, 1, 0, 0) // 同一天不重复
	e.runUntil(t, bj(2027, time.December, 18, 12))
	count(t, e, 2, 0, 0) // 次日再次告警
	e.runUntil(t, bj(2027, time.December, 31, 22))
	count(t, e, 15, 0, 0)

	// 跨年后来源仍只给到去年年底：整份拒绝，日历缺失。
	e.runUntil(t, bj(2028, time.January, 1, 12))
	count(t, e, 15, 1, 0)
	e.runUntil(t, bj(2028, time.January, 2, 12))
	count(t, e, 15, 2, 0)
	if n := e.logs.count("取交易日历失败"); n < 1 || n > 2 {
		t.Errorf("失败日志应按天去重：%d 次", n)
	}
	if st := s.Status(); st.State != StateMissing || st.LastError == nil {
		t.Errorf("Status = %+v", st)
	}
	e.src.set(publishedThrough(date(2028, time.December, 31), trading))
	e.runUntil(t, bj(2028, time.January, 5, 12))
	count(t, e, 15, 2, 1)

	t.Run("首次启动成功时不报缺失", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.start(t)
		count(t, e, 0, 0, 0)
	})
	t.Run("首次启动取数失败立即告警", func(t *testing.T) {
		e := newEnv(t, testStart)
		e.src.set(failing(errPluginStarting))
		e.start(t)
		count(t, e, 0, 1, 0)
		e.nextCall(t)
		count(t, e, 0, 1, 0)
	})
}

func TestAlertGraceWhileSourceStarting(t *testing.T) {
	const missing, failed, waiting = "交易日历缺失", "取交易日历失败", "插件还在启动"
	errBoot := fmt.Errorf("%w: 插件启动中", history.ErrUnavailable)
	newStarting := func(t *testing.T, first respondFunc) (*env, *Service) {
		t.Helper()
		e := newEnv(t, testStart)
		e.tune = func(o *Options) { o.SourceStarting = func(err error) bool { return errors.Is(err, errBoot) } }
		e.src.set(first)
		return e, e.start(t)
	}
	t.Run("启动完成后取到，不告警", func(t *testing.T) {
		e, s := newStarting(t, failing(errBoot))
		e.nextCall(t)
		e.src.set(publishedThrough(date(2028, time.December, 31), trading))
		e.nextCall(t)
		wantTrading(t, s, date(2027, time.March, 1), true)
		if a, b, c := e.logs.count(missing), e.logs.count(failed), e.logs.count(waiting); a != 0 || b != 0 || c != 2 {
			t.Errorf("缺失 %d、失败 %d、等待 %d，期望 0、0、2", a, b, c)
		}
	})
	t.Run("超过宽限期仍在启动则告警", func(t *testing.T) {
		e, _ := newStarting(t, failing(errBoot))
		e.runUntil(t, testStart.Add(2*time.Minute))
		if n := e.logs.count(missing); n != 0 {
			t.Errorf("宽限期内告警了 %d 次", n)
		}
		e.nextCall(t)
		if a, b := e.logs.count(missing), e.logs.count(failed); a != 1 || b != 1 {
			t.Errorf("缺失 %d、失败 %d，期望 1、1", a, b)
		}
	})
	t.Run("别的错误不宽限", func(t *testing.T) {
		e, _ := newStarting(t, failing(history.ErrBadUsage))
		if a, b := e.logs.count(missing), e.logs.count(failed); a != 1 || b != 1 {
			t.Errorf("缺失 %d、失败 %d，期望 1、1", a, b)
		}
	})
	t.Run("成功过一次之后不再宽限", func(t *testing.T) {
		// 取到的日历只到今天，次日就缺失了。
		e, _ := newStarting(t, publishedThrough(date(2027, time.March, 1), trading))
		e.src.set(failing(errBoot))
		e.runUntil(t, testStart.Add(24*time.Hour))
		if a, b := e.logs.count(missing), e.logs.count(waiting); a != 1 || b != 0 {
			t.Errorf("缺失 %d、等待 %d，期望 1、0", a, b)
		}
	})
}

func TestFailureLogPerCause(t *testing.T) {
	e := newEnv(t, testStart)
	e.src.set(failing(errPluginStarting))
	e.start(t)
	count := func(want int) {
		t.Helper()
		if n := e.logs.count("取交易日历失败"); n != want {
			t.Errorf("失败日志 %d 次，期望 %d", n, want)
		}
	}
	e.nextCall(t)
	count(1)                                                            // 同一原因一天一次
	e.src.set(publishedThrough(date(2027, time.February, 28), trading)) // 不含今天，整份拒绝
	e.nextCall(t)
	count(2)
	e.nextCall(t)
	count(2)
	e.src.set(failing(history.ErrBadUsage))
	e.nextCall(t)
	count(3)
}

// monoClock 像生产时钟一样返回带单调时钟读数的时间，墙钟仍由假时钟决定。
type monoClock struct{ *fakeClock }

func (c monoClock) Now() time.Time {
	now := time.Now()
	return now.Add(c.fakeClock.Now().Sub(now))
}

// hasMonotonic 靠 String 的文档约定：带单调时钟读数的时间在末尾多出 m=±<秒> 一段。
func hasMonotonic(at time.Time) bool { return strings.Contains(at.String(), " m=") }

// 两个都带单调读数的时间只按单调时钟比较：系统时间被调回看不出来，休眠的时长也不算。
// 所以本包保存下来的时刻都必须已经去掉单调读数。
func TestStoredTimesAreWallClock(t *testing.T) {
	e := newEnv(t, testStart)
	e.tune = func(o *Options) { o.Clock = monoClock{e.clk} }
	if !hasMonotonic(monoClock{e.clk}.Now()) {
		t.Fatal("测试时钟没有单调读数，本用例失效")
	}
	wall := func(name string, at time.Time) {
		t.Helper()
		if at.IsZero() || hasMonotonic(at) {
			t.Errorf("%s = %s：应非零且不带单调读数", name, at)
		}
	}
	e.src.set(failing(errPluginStarting))
	s := e.start(t)
	e.close(t, s) // 协程退出后才能读它的状态
	wall("fetch.failedAt", s.upd.fetch.failedAt)
	wall("fetch.at", s.upd.fetch.at)

	e.src.set(publishedThrough(date(2028, time.December, 31), trading))
	e.setChangeError(errors.New("任务行损坏"))
	s = e.start(t)
	e.close(t, s)
	wall("快照的 updatedAt", s.snap.Load().updatedAt)
	wall("Status.LastSuccess", s.Status().LastSuccess)
	wall("fetchedAt", s.upd.fetchedAt)
	wall("change.failedAt", s.upd.change.failedAt)
	wall("change.at", s.upd.change.at)
}

func TestOnChangeRetriedWithoutRefetch(t *testing.T) {
	e := newEnv(t, testStart)
	e.setChangeError(errors.New("任务行损坏"))
	e.start(t)
	e.tick(t)
	e.tick(t)
	e.setChangeError(nil)
	e.tick(t)
	var got []time.Duration
	for _, at := range e.changeTimes() {
		got = append(got, at.Sub(testStart))
	}
	if want := "[0s 10s 30s 1m10s]"; fmt.Sprint(got) != want {
		t.Errorf("onChange 调用时刻 = %v，期望 %s", got, want)
	}
	if n := len(e.src.log()); n != 1 {
		t.Errorf("重试 onChange 不应重新取数：%d 次", n)
	}

	// 内容没变不调用；变了才调用。
	e.nextCall(t)
	if n := len(e.changeTimes()); n != 4 {
		t.Errorf("内容没变时 onChange 被调用：%d 次", n)
	}
	e.src.set(publishedThrough(date(2028, time.December, 31), func(d civil.Date) bool {
		return trading(d) && d != date(2027, time.June, 1)
	}))
	e.setChangeError(scheduler.ErrNotRunning)
	e.nextCall(t)
	if n := len(e.changeTimes()); n != 5 {
		t.Errorf("内容变化后应调用 onChange：%d 次", n)
	}
	e.nextCall(t)
	if n := len(e.changeTimes()); n != 5 {
		t.Errorf("ErrNotRunning 后不应重试：%d 次", n)
	}
}

func TestCloseStopsUpdater(t *testing.T) {
	t.Run("取数过程中关闭", func(t *testing.T) {
		e := newEnv(t, testStart)
		entered := make(chan struct{})
		// 来源在被取消后仍交出数据：也不能再写库。
		e.src.set(func(ctx context.Context, start, end civil.Date) ([]*historyv1.CalendarDay, error) {
			close(entered)
			<-ctx.Done()
			return genDays(start, end, trading), nil
		})
		s := e.open(t)
		if err := s.Start(func(context.Context) error { t.Error("不应调用 onChange"); return nil }); err != nil {
			t.Fatal(err)
		}
		<-entered
		e.close(t, s)
		select {
		case <-s.done:
		default:
			t.Fatal("Close 返回时协程还没退出")
		}
		if got := e.stored(t); got != nil {
			t.Errorf("关闭之后写了库：[%s, %s]", got.first, got.last)
		}
		wantUnknown(t, s, date(2027, time.March, 1))
		e.close(t, s) // 可重复调用
	})
	t.Run("没有启动", func(t *testing.T) {
		e := newEnv(t, testStart)
		s := e.open(t)
		e.close(t, s)
		e.close(t, s)
		if err := s.Start(func(context.Context) error { return nil }); err == nil {
			t.Error("Close 之后 Start 应失败")
		}
	})
	t.Run("关闭后仍可查询", func(t *testing.T) {
		e := newEnv(t, testStart)
		s := e.start(t)
		if err := s.Start(func(context.Context) error { return nil }); err == nil {
			t.Error("重复 Start 应失败")
		}
		e.close(t, s)
		wantTrading(t, s, date(2027, time.March, 1), true)
	})
	t.Run("等待超时后可再次关闭", func(t *testing.T) {
		e := newEnv(t, testStart)
		entered, release := make(chan struct{}), make(chan struct{})
		s := e.open(t)
		if err := s.Start(func(context.Context) error { close(entered); <-release; return nil }); err != nil {
			t.Fatal(err)
		}
		<-entered
		expired, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.Close(expired); !errors.Is(err, context.Canceled) {
			t.Errorf("Close = %v", err)
		}
		close(release)
		e.close(t, s)
	})
}

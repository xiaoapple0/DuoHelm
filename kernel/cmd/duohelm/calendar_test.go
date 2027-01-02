package main

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/calendar"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// calendarSourceFunc 把函数当作交易日历来源。
type calendarSourceFunc func(context.Context, *historyv1.ListCalendarDaysRequest) (*historyv1.ListCalendarDaysResponse, error)

func (f calendarSourceFunc) ListCalendarDays(ctx context.Context, req *historyv1.ListCalendarDaysRequest) (*historyv1.ListCalendarDaysResponse, error) {
	return f(ctx, req)
}

func useCalendarSource(f calendarSourceFunc) func(*calendar.Options) {
	return func(o *calendar.Options) { o.Source = f }
}

// daemon 级测试里日历服务与引擎都用系统时间，所以编造的日历按请求范围与真实的今天生成：
// 周末、每年的元旦 / 五一 / 国庆假期，以及今天起的前三个日期休市。
func daemonHoliday(today, d civil.Date) bool {
	weekend := d.Weekday() == time.Saturday || d.Weekday() == time.Sunday
	fixed := d.Month == time.January && d.Day <= 3 || d.Month == time.May && d.Day <= 5 || d.Month == time.October && d.Day <= 7
	soon := d.Compare(today) >= 0 && d.Compare(today.AddDays(2)) <= 0
	return weekend || fixed || soon
}

func fakeCalendarDays(t *testing.T, today civil.Date, req *historyv1.ListCalendarDaysRequest) *historyv1.ListCalendarDaysResponse {
	t.Helper()
	start, err := time.Parse(time.DateOnly, req.GetStartDate())
	if err != nil {
		t.Errorf("start_date: %v", err)
	}
	end, err := time.Parse(time.DateOnly, req.GetEndDate())
	if err != nil {
		t.Errorf("end_date: %v", err)
	}
	resp := &historyv1.ListCalendarDaysResponse{UpstreamRequests: 2}
	for at := start; !at.After(end); at = at.AddDate(0, 0, 1) {
		d := civil.DateOf(at)
		resp.Days = append(resp.Days, &historyv1.CalendarDay{Date: d.String(), IsTradingDay: !daemonHoliday(today, d)})
	}
	return resp
}

func TestDaemonUsesStoredCalendar(t *testing.T) {
	testsandbox.New(t)
	loc, err := scheduler.Location()
	if err != nil {
		t.Fatal(err)
	}
	today := civil.DateOf(time.Now().In(loc))
	next := today
	for daemonHoliday(today, next) {
		next = next.AddDays(1)
	}
	wantNext := time.Date(next.Year, next.Month, next.Day, 9, 30, 0, 0, loc).UnixNano()
	trading := scheduler.Task{
		ID: "daily", Handler: "e2e_probe", Enabled: true, Misfire: scheduler.MisfireSkip{},
		Trigger: scheduler.TradingDayAt{Exchange: "sse", At: civil.TimeOfDay{Hour: 9, Minute: 30}},
	}
	nextRun := func(h *daemonHarness) int64 {
		t.Helper()
		resp, err := cliClient(t, h).ListTasks(context.Background(), connect.NewRequest(&kernelv1.ListTasksRequest{}))
		if err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
		for _, task := range resp.Msg.GetTasks() {
			if task.GetId() == trading.ID {
				return task.GetNextRunNs()
			}
		}
		t.Fatalf("任务列表里没有 %s: %v", trading.ID, resp.Msg.GetTasks())
		return 0
	}

	dataDir := filepath.Join(t.TempDir(), "data")
	release := make(chan struct{})
	ran := make(chan struct{}, 1)
	h := startDaemon(t, daemonConfig{
		PluginsDir: t.TempDir(), DataDir: dataDir,
		setupScheduler: func(r *scheduler.Registry) {
			if err := r.RegisterHandler("e2e_probe", func(context.Context, scheduler.RunInfo) error { ran <- struct{}{}; return nil }); err != nil {
				t.Error(err)
			}
		},
		calendarTune: useCalendarSource(func(ctx context.Context, req *historyv1.ListCalendarDaysRequest) (*historyv1.ListCalendarDaysResponse, error) {
			select {
			case <-release:
				return fakeCalendarDays(t, today, req), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	})
	ctx := context.Background()
	if err := h.ready.Tasks.Upsert(ctx, trading); err != nil {
		t.Fatal(err)
	}
	// 登记后不调用 Reload：这个一次性任务只有在日历到手、日历服务通知引擎 Reload 时才会被排上。
	once := scheduler.Task{
		ID: "once", Handler: "e2e_probe", Enabled: true, Misfire: scheduler.MisfireSkip{},
		Trigger: scheduler.Once{At: time.Now().Add(10 * time.Second)},
	}
	if err := h.ready.Tasks.Upsert(ctx, once); err != nil {
		t.Fatal(err)
	}
	if got := nextRun(h); got != 0 {
		t.Errorf("取到日历之前下次运行时间应为空: %d", got)
	}
	close(release)
	select {
	case <-ran:
	case <-time.After(30 * time.Second):
		t.Fatal("取到日历后引擎没有重新装载任务")
	}
	if got := nextRun(h); got != wantNext {
		t.Errorf("下次运行时间 = %d，期望 %d（%s）", got, wantNext, next)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}

	// 重启且来源不可用：用本地日历，结果不变。
	var calls atomic.Int32
	h = startDaemon(t, daemonConfig{
		PluginsDir: t.TempDir(), DataDir: dataDir,
		calendarTune: useCalendarSource(func(context.Context, *historyv1.ListCalendarDaysRequest) (*historyv1.ListCalendarDaysResponse, error) {
			calls.Add(1)
			return nil, history.ErrUnavailable
		}),
	})
	if got := nextRun(h); got != wantNext {
		t.Errorf("重启后下次运行时间 = %d，期望 %d", got, wantNext)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("24 小时内重启不应重复取数: %d 次", n)
	}
}

// 插件还在启动时的取数失败不是故障：走真实的托管器与历史入口，不发缺失告警。
func TestDaemonCalendarWaitsForStartingPlugin(t *testing.T) {
	testsandbox.New(t)
	plugins := t.TempDir()
	writePlugin(t, plugins, "history", strings.Replace(manifestFor("example.duohelm.history"),
		`"duohelm.plugin.v1 ^1.0"`, `"duohelm.plugin.v1 ^1.0", "duohelm.marketdata.history.v1 ^1.0"`, 1))
	release := make(chan struct{})
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{
		PluginsDir: plugins, DataDir: filepath.Join(t.TempDir(), "data"),
		// 构造启动命令时停住，插件就一直处于 starting；停用插件之前放行。
		tune: tuneBuilder(func(supervisor.LaunchSpec) (*exec.Cmd, error) {
			<-release
			return nil, errors.New("测试结束")
		}),
		beforeStopPlugins: func() { close(release) },
	}, logs.logger())
	eventually(t, 30*time.Second, "等待插件启动的日志", func() bool { return strings.Contains(logs.String(), "插件还在启动") })
	if st := h.ready.Calendar.Status(); !errors.Is(st.LastError, supervisor.ErrPluginUnavailable) {
		t.Errorf("Status = %+v", st)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
	if got := logs.String(); strings.Contains(got, "交易日历缺失") || strings.Contains(got, "取交易日历失败") {
		t.Errorf("插件启动中不应告警:\n%s", got)
	}
}

func TestDaemonWithoutCalendarSource(t *testing.T) {
	testsandbox.New(t)

	// 没有历史插件：正常启动和停机，有缺失告警。
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: filepath.Join(t.TempDir(), "data")}, logs.logger())
	eventually(t, 30*time.Second, "日历缺失告警", func() bool { return strings.Contains(logs.String(), "交易日历缺失") })
	if st := h.ready.Calendar.Status(); st.State != calendar.StateMissing || !errors.Is(st.LastError, history.ErrUnavailable) {
		t.Errorf("Status = %+v", st)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}

	// 日历服务先于历史行情入口关闭：取数进行中停机，取数被取消的那一刻入口还开着。
	var client atomic.Pointer[history.Client]
	entered, atCancel := make(chan struct{}), make(chan error, 1)
	h = startDaemon(t, daemonConfig{
		PluginsDir: t.TempDir(), DataDir: filepath.Join(t.TempDir(), "data"),
		calendarTune: useCalendarSource(func(ctx context.Context, _ *historyv1.ListCalendarDaysRequest) (*historyv1.ListCalendarDaysResponse, error) {
			close(entered)
			<-ctx.Done()
			atCancel <- listCalendar(client.Load())
			return nil, ctx.Err()
		}),
	})
	client.Store(h.ready.History)
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("日历服务没有开始取数")
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
	if err := <-atCancel; errors.Is(err, history.ErrClosed) || !errors.Is(err, history.ErrUnavailable) {
		t.Errorf("日历服务关闭时历史行情入口应仍开着: %v", err)
	}
}

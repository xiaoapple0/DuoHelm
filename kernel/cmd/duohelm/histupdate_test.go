package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/histupdate"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/histupdate/runner"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
)

// historyUpdateSource 是历史行情更新用的假来源：K 线由 bars 决定，复权因子为空。
type historyUpdateSource struct {
	bars func(context.Context, *historyv1.ListBarsRequest) (*historyv1.ListBarsResponse, error)
}

func (s historyUpdateSource) ListBars(ctx context.Context, req *historyv1.ListBarsRequest) (*historyv1.ListBarsResponse, error) {
	return s.bars(ctx, req)
}

func (historyUpdateSource) ListAdjustFactors(context.Context, *historyv1.ListAdjustFactorsRequest) (*historyv1.ListAdjustFactorsResponse, error) {
	return &historyv1.ListAdjustFactorsResponse{}, nil
}

type fixedUniverse universe.Snapshot

func (u fixedUniverse) Current() (universe.Snapshot, <-chan struct{}) {
	return universe.Snapshot(u), nil
}

// idleClock 的定时器永远不到点，创建时往 waiting 送一个信号：让更新停在等待重试里。
type idleClock struct{ waiting chan struct{} }

func (idleClock) Now() time.Time { return time.Now() }

func (c idleClock) NewTimer(time.Time) scheduler.Timer {
	select {
	case c.waiting <- struct{}{}:
	default:
	}
	return idleTimer{}
}

type idleTimer struct{}

func (idleTimer) C() <-chan time.Time { return nil }
func (idleTimer) Stop() bool          { return true }

func useHistoryUpdate(src historyUpdateSource, clock scheduler.Clock) func(*histupdate.Source, *runner.Options) {
	return func(s *histupdate.Source, o *runner.Options) {
		*s = src
		sym, err := marketdata.ParseSymbol("600000.SH")
		if err != nil {
			panic(err)
		}
		o.Universe = fixedUniverse{IndexReady: true, All: []marketdata.Symbol{sym}}
		o.Clock = clock
	}
}

// triggerHistoryUpdate 用一次性任务触发同一个 handler（生产任务要等到交易日 20:00），返回运行事件。
func triggerHistoryUpdate(t *testing.T, h *daemonHarness) <-chan scheduler.RunEvent {
	t.Helper()
	ctx := context.Background()
	sub := h.ready.Bus.Subscribe(scheduler.TopicRunFinished, 8)
	t.Cleanup(sub.Close)
	if err := h.ready.Tasks.Upsert(ctx, scheduler.Task{
		ID: "history-once", Handler: runner.TaskID, Enabled: true, Misfire: scheduler.MisfireSkip{},
		Trigger: scheduler.Once{At: time.Now().Add(2 * time.Second)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.ready.Engine.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	out := make(chan scheduler.RunEvent, 1)
	go func() {
		for ev := range sub.C() {
			if run, ok := ev.Payload.(scheduler.RunEvent); ok && run.TaskID == "history-once" {
				out <- run
				return
			}
		}
	}()
	return out
}

func awaitSignal[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(60 * time.Second):
		t.Fatalf("没有等到%s", what)
		panic("unreachable")
	}
}

func TestDaemonRegistersHistoryUpdateOnce(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg := daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}
	for range 2 {
		h := startDaemon(t, cfg)
		resp, err := cliClient(t, h).ListTasks(context.Background(), connect.NewRequest(&kernelv1.ListTasksRequest{}))
		if err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
		if tasks := resp.Msg.GetTasks(); len(tasks) != 1 || tasks[0].GetId() != runner.TaskID || !tasks[0].GetEnabled() {
			t.Errorf("任务列表 = %v，期望只有启用的 %s", tasks, runner.TaskID)
		}
		if err := h.stop(t); err != nil {
			t.Fatalf("停机: %v", err)
		}
	}
	if rows := readAudit(t, dataDir); countAction(rows, "scheduler.task.upsert") != 1 {
		t.Errorf("重启不应增加任务审计: %v", actions(rows))
	}
}

func TestDaemonRunsHistoryUpdate(t *testing.T) {
	testsandbox.New(t)
	loc, err := scheduler.Location()
	if err != nil {
		t.Fatal(err)
	}
	// 每次查询都在请求的最后一天给出数据。
	src := historyUpdateSource{bars: func(_ context.Context, req *historyv1.ListBarsRequest) (*historyv1.ListBarsResponse, error) {
		bar := &historyv1.Bar{TradeDate: req.GetEndDate(), OpenPriceE4: 100_000, HighPriceE4: 100_000, LowPriceE4: 100_000, ClosePriceE4: 100_000, Volume: 100}
		if req.GetInterval() == historyv1.BarInterval_BAR_INTERVAL_FIVE_MINUTES {
			d, err := time.ParseInLocation(time.DateOnly, req.GetEndDate(), loc)
			if err != nil {
				return nil, err
			}
			ns := d.Add(14*time.Hour + 55*time.Minute).UnixNano()
			bar.StartTimeNs = &ns
		}
		return &historyv1.ListBarsResponse{Bars: []*historyv1.Bar{bar}}, nil
	}}
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), historyUpdateTune: useHistoryUpdate(src, nil)})
	run := awaitSignal(t, triggerHistoryUpdate(t, h), "更新结束")
	if run.Status != scheduler.RunSucceeded {
		t.Fatalf("运行结果 = %s %q", run.Status, run.Reason)
	}
	sym, err := marketdata.ParseSymbol("600000.SH")
	if err != nil {
		t.Fatal(err)
	}
	for _, iv := range []marketdata.Interval{marketdata.IntervalDay, marketdata.Interval5Min} {
		bars, err := barstore.New(h.ready.Market).HistoryBars(context.Background(), iv, barstore.Range{Symbol: sym, Last: 10})
		if err != nil || len(bars) == 0 {
			t.Errorf("行情库里应有 %v 周期的 K 线: %d 根, %v", iv, len(bars), err)
		}
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
}

func TestHistoryUpdateTimeout(t *testing.T) {
	if got := historyUpdateTimeout(runner.Task()); got != 4*time.Hour {
		t.Errorf("历史行情更新的超时 = %s，期望 4h", got)
	}
	if got := historyUpdateTimeout(scheduler.Task{ID: runner.TaskID, Handler: "other"}); got != 0 {
		t.Errorf("其他任务应返回 0（用默认值），实际 %s", got)
	}
}

func TestDaemonStopsHistoryUpdateFirst(t *testing.T) {
	t.Run("等待重试中", func(t *testing.T) {
		testsandbox.New(t)
		clock := idleClock{waiting: make(chan struct{}, 1)}
		src := historyUpdateSource{bars: func(context.Context, *historyv1.ListBarsRequest) (*historyv1.ListBarsResponse, error) {
			return nil, history.ErrUnavailable
		}}
		// 复权因子的假来源总是成功，所以只有日线与 5 分钟线两项出错；第一轮后它们仍可重试。
		h := startDaemon(t, daemonConfig{
			PluginsDir: t.TempDir(), shutdownTimeout: 10 * time.Second, historyUpdateTune: useHistoryUpdate(src, clock),
		})
		triggerHistoryUpdate(t, h)
		awaitSignal(t, clock.waiting, "更新进入等待")
		if err := h.stop(t); err != nil {
			t.Fatalf("等待重试时停机应成功: %v", err)
		}
	})
	t.Run("取数中", func(t *testing.T) {
		testsandbox.New(t)
		var hist *history.Client
		entered, afterCancel := make(chan struct{}, 1), make(chan error, 1)
		src := historyUpdateSource{bars: func(ctx context.Context, _ *historyv1.ListBarsRequest) (*historyv1.ListBarsResponse, error) {
			entered <- struct{}{}
			<-ctx.Done()
			_, err := hist.ListBars(context.Background(), &historyv1.ListBarsRequest{MaxUpstreamRequests: 1})
			afterCancel <- err
			return nil, ctx.Err()
		}}
		h := startDaemon(t, daemonConfig{
			PluginsDir: t.TempDir(), shutdownTimeout: 10 * time.Second, historyUpdateTune: useHistoryUpdate(src, nil),
		})
		hist = h.ready.History
		triggerHistoryUpdate(t, h)
		awaitSignal(t, entered, "取数开始")
		if err := h.stop(t); err != nil {
			t.Fatalf("取数中停机应成功: %v", err)
		}
		if err := awaitSignal(t, afterCancel, "取数被取消"); errors.Is(err, history.ErrClosed) {
			t.Errorf("取数被取消时历史行情入口不应已关闭: %v", err)
		}
	})
}

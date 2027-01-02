package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/histupdate"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

var internalErr = status.Error(codes.Internal, "boom")

// ---- 真实取数 ----

// dump 返回一只证券本地的全部日线、5 分钟线与复权因子的文本形式。
func dump(t *testing.T, e *marketEnv, sym marketdata.Symbol) []string {
	t.Helper()
	bars := barstore.New(e.m)
	all := barstore.Range{Symbol: sym, From: civil.Date{Year: 2000, Month: 1, Day: 1}, To: civil.Date{Year: 2100, Month: 1, Day: 1}}
	var out []string
	for _, iv := range []marketdata.Interval{marketdata.IntervalDay, marketdata.Interval5Min} {
		got, err := bars.HistoryBars(ctx, iv, all)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range got {
			out = append(out, fmt.Sprintf("%s %s %d", b.TradeDate, b.Start.In(cst).Format("15:04"), b.Close))
		}
	}
	factors, err := bars.AdjustFactors(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range factors {
		out = append(out, fmt.Sprintf("factor %s %d", f.ExDate, f.BackFactorE8))
	}
	return out
}

func TestRunUpdatesAllKinds(t *testing.T) {
	e := newMarketEnv(t)
	syms := symbols("000001.SZ", "159915.SZ", "510300.SH", "600000.SH")
	src := &fakeSource{days: []civil.Date{mar(5)}, price: 100_000}
	if err := e.runner(src, syms).Run(ctx, scheduled(at(5, 20, 0))); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"day 000001.SZ", "day 159915.SZ", "day 510300.SH", "day 600000.SH",
		"factor 600000.SH", // 深市股票与 ETF 的复权因子不请求
		"5min 000001.SZ", "5min 159915.SZ", "5min 510300.SH", "5min 600000.SH",
	}
	if got := src.take(); !slices.Equal(got, want) {
		t.Errorf("请求顺序:\n got %q\nwant %q", got, want)
	}
	for _, sym := range syms {
		rows := 3 // 一根日线、两根 5 分钟线
		if sym.String() == "600000.SH" {
			rows = 4
		}
		if got := dump(t, e, sym); len(got) != rows {
			t.Errorf("%s 的本地数据 = %q，期望 %d 条", sym, got, rows)
		}
	}
}

func TestResumesFromSavedProgress(t *testing.T) {
	e := newMarketEnv(t)
	syms := stocks(2)
	src := &fakeSource{days: []civil.Date{mar(5)}, price: 100_000}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	src.hook = func(c context.Context, req string) error {
		if req == "factor 600001.SH" {
			cancel()
			return c.Err()
		}
		return nil
	}
	if err := e.runner(src, syms).Run(runCtx, scheduled(at(5, 20, 0))); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后应返回取消错误: %v", err)
	}
	src.take()
	src.hook = nil
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	e.open()
	if err := e.runner(src, syms).Run(ctx, scheduled(at(5, 20, 0))); err != nil {
		t.Fatal(err)
	}
	want := []string{"factor 600001.SH", "5min 600000.SH", "5min 600001.SH"}
	if got := src.take(); !slices.Equal(got, want) {
		t.Errorf("续跑只应请求没完成的项:\n got %q\nwant %q", got, want)
	}
}

func TestSourceFailureKeepsLocalData(t *testing.T) {
	e := newMarketEnv(t)
	sym := stocks(1)
	src := &fakeSource{days: []civil.Date{mar(4)}, price: 100_000}
	if err := e.runner(src, sym).Run(ctx, scheduled(at(4, 20, 0))); err != nil {
		t.Fatal(err)
	}
	before := dump(t, e, sym[0])
	src.days, src.price = []civil.Date{mar(4), mar(5)}, 200_000
	src.hook = func(context.Context, string) error { return internalErr }
	if err := e.runner(src, sym).Run(ctx, scheduled(at(5, 20, 0))); err == nil {
		t.Fatal("来源失败时运行应返回错误")
	}
	if got := dump(t, e, sym[0]); len(before) != 4 || !slices.Equal(got, before) {
		t.Errorf("本地旧数据应保持不变:\n got %q\nwant %q", got, before)
	}
	if got := e.through(sym[0], histupdate.KindDay); got != "2027-03-04" {
		t.Errorf("日线进度 = %s", got)
	}
}

func TestProgressAheadOfTarget(t *testing.T) {
	e := newMarketEnv(t)
	sym := stocks(1)
	for kind := range 3 {
		e.exec(`INSERT INTO history_update_progress (symbol, kind, from_day, through_day) VALUES (?, ?, '2026-01-05', '2027-03-10')`,
			sym[0].String(), kind+1)
	}
	src := &fakeSource{}
	if err := e.runner(src, sym).Run(ctx, scheduled(at(5, 20, 0))); err != nil {
		t.Fatal(err)
	}
	if got := src.take(); !slices.Equal(got, []string{"factor 600000.SH"}) {
		t.Errorf("只有复权因子要重新请求: %q", got)
	}
	for kind, want := range map[histupdate.Kind]string{
		histupdate.KindDay: "2027-03-10", histupdate.Kind5Min: "2027-03-10", histupdate.KindAdjustFactor: "2027-03-05",
	} {
		if got := e.through(sym[0], kind); got != want {
			t.Errorf("%s进度 = %s，期望 %s", kind, got, want)
		}
	}
}

// ---- 假 Items ----

func key(c call) string { return c.sym + " " + c.kind.String() }

func countCalls(calls []call) map[string]int {
	out := map[string]int{}
	for _, c := range calls {
		out[key(c)]++
	}
	return out
}

func index(c call) int {
	n, _ := strconv.Atoi(strings.TrimSuffix(c.sym, ".SH"))
	return n - 600000
}

func wantWaits(t *testing.T, h *harness, want []time.Duration) {
	t.Helper()
	if !slices.Equal(h.clock.waits, want) {
		t.Errorf("等待 = %v，期望 %v", h.clock.waits, want)
	}
}

func wantError(t *testing.T, err error, target error, text string) {
	t.Helper()
	if err == nil || (target != nil && !errors.Is(err, target)) || !strings.Contains(err.Error(), text) {
		t.Errorf("err = %v，期望包含 %q 并匹配 %v", err, text, target)
	}
}

func TestSettledItemsAreNotRetried(t *testing.T) {
	h := newHarness(t, stocks(2))
	var failedOnce bool
	h.items.fn = func(_ context.Context, c call, _ int) (histupdate.Result, error) {
		switch key(c) {
		case "600000.SH 日线":
			return pending()
		case "600000.SH 复权因子":
			return histupdate.Result{State: histupdate.StateUnsupported}, nil
		case "600000.SH 5 分钟线":
			return done(0)
		case "600001.SH 5 分钟线":
			if !failedOnce {
				failedOnce = true
				return fail(history.ErrUnavailable)
			}
		}
		return done(1)
	}
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	for k, n := range countCalls(h.items.snapshot()) {
		want := 1
		if k == "600001.SH 5 分钟线" {
			want = 2
		}
		if n != want {
			t.Errorf("%s 调用了 %d 次，期望 %d", k, n, want)
		}
	}
}

func TestDailyLimitStopsRunAndResumes(t *testing.T) {
	h := newHarness(t, stocks(3))
	limited := true
	fetched := map[string]int{}
	h.items.fn = func(_ context.Context, c call, n int) (histupdate.Result, error) {
		if limited && n == 4 {
			return fail(fmt.Errorf("查询: %w", history.ErrDailyLimit))
		}
		if fetched[key(c)] > 0 {
			return done(0)
		}
		fetched[key(c)]++
		return done(1)
	}
	wantError(t, h.run(), history.ErrDailyLimit, "完成 3 项，未完成 6 项")
	if got := len(h.items.snapshot()); got != 4 {
		t.Errorf("达到每日上限后不应再调用: %d 次", got)
	}
	wantWaits(t, h, nil)
	limited = false
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if len(fetched) != 9 {
		t.Errorf("下次运行应处理其余项: %v", fetched)
	}
}

func TestOneFailureDoesNotBlockOthers(t *testing.T) {
	h := newHarness(t, stocks(5))
	h.items.fn = func(_ context.Context, c call, _ int) (histupdate.Result, error) {
		if c.sym == "600002.SH" {
			return fail(internalErr)
		}
		return done(1)
	}
	wantError(t, h.run(), internalErr, "完成 12 项，未完成 3 项")
	for k, n := range countCalls(h.items.snapshot()) {
		want := 1
		if strings.HasPrefix(k, "600002.SH") {
			want = 2
		}
		if n != want {
			t.Errorf("%s 调用了 %d 次，期望 %d", k, n, want)
		}
	}
}

func TestBreakerThreshold(t *testing.T) {
	for _, failing := range []int{9, 10} {
		t.Run(strconv.Itoa(failing), func(t *testing.T) {
			h := newHarness(t, stocks(12))
			h.items.fn = func(_ context.Context, c call, _ int) (histupdate.Result, error) {
				if c.kind == histupdate.KindDay && index(c) < failing {
					if index(c)%2 == 0 {
						return fail(fmt.Errorf("查询: %w", histupdate.ErrBadResponse))
					}
					return fail(internalErr)
				}
				return done(1)
			}
			wantError(t, h.run(), nil, fmt.Sprintf("未完成 %d 项", failing))
			calls := h.items.snapshot()
			if failing == 10 { // 第 10 项出错即结束本轮；下一轮这一类排在其他类别后面
				if next := calls[10]; next.waits != 1 || next.kind != histupdate.KindAdjustFactor {
					t.Errorf("第 11 次调用 = %+v，期望等待一次之后从复权因子开始", next)
				}
				return
			}
			first := map[string]int{}
			for _, c := range calls {
				if _, ok := first[key(c)]; !ok {
					first[key(c)] = c.waits
				}
			}
			for k, waits := range first {
				if waits != 0 {
					t.Errorf("%s 没有在第一轮取到（等待 %d 次之后）", k, waits)
				}
			}
		})
	}
}

func TestSystemicErrorsAreBounded(t *testing.T) {
	for name, errOf := range map[string]func(n int) error{
		"全部 INTERNAL": func(int) error { return internalErr },
		"全部坏响应":       func(int) error { return histupdate.ErrBadResponse },
		"与不可用交替":      func(n int) error { return []error{internalErr, history.ErrUnavailable}[n%2] },
		"与未归类错误交替":    func(n int) error { return []error{internalErr, errors.New("磁盘")}[n%2] },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, stocks(400))
			errored := map[int]int{} // 等待次数 → 这一轮出错的调用数
			total := 0
			h.items.fn = func(_ context.Context, c call, _ int) (histupdate.Result, error) {
				switch {
				case index(c)%5 == 0:
					return done(0)
				case index(c)%7 == 0:
					return histupdate.Result{State: histupdate.StateUnsupported}, nil
				}
				errored[c.waits]++
				total++
				return fail(errOf(total))
			}
			wantError(t, h.run(), nil, "未完成")
			if total != 80 {
				t.Errorf("出错的调用共 %d 次，期望 80", total)
			}
			for round, n := range errored {
				if n > 10 {
					t.Errorf("第 %d 轮出错 %d 项", round+1, n)
				}
			}
			wantWaits(t, h, retryWaits)
		})
	}
}

func TestFailingKindDoesNotBlockOtherKinds(t *testing.T) {
	h := newHarness(t, stocks(100))
	succeeded := map[histupdate.Kind]int{}
	h.items.fn = func(_ context.Context, c call, _ int) (histupdate.Result, error) {
		if c.kind == histupdate.KindDay {
			return fail(internalErr)
		}
		succeeded[c.kind]++
		return done(1)
	}
	wantError(t, h.run(), internalErr, "完成 200 项，未完成 100 项")
	if succeeded[histupdate.KindAdjustFactor] != 100 || succeeded[histupdate.Kind5Min] != 100 {
		t.Errorf("复权因子与 5 分钟线应全部完成: %v", succeeded)
	}
}

func TestPermanentItemErrors(t *testing.T) {
	h := newHarness(t, stocks(3))
	h.items.fn = func(_ context.Context, c call, _ int) (histupdate.Result, error) {
		switch key(c) {
		case "600000.SH 日线":
			return fail(histupdate.ErrInvalid)
		case "600001.SH 日线":
			return fail(histupdate.ErrCorrupt)
		}
		return done(1)
	}
	wantError(t, h.run(), histupdate.ErrInvalid, "完成 7 项，未完成 2 项")
	if got := len(h.items.snapshot()); got != 9 {
		t.Errorf("每项只应调用一次: %d", got)
	}
	wantWaits(t, h, nil)
}

func TestRetryWaitsAndGivesUp(t *testing.T) {
	for name, err := range map[string]error{"不可用": history.ErrUnavailable, "未归类错误": errors.New("磁盘")} {
		t.Run("一直"+name, func(t *testing.T) {
			h := newHarness(t, stocks(30))
			h.items.fn = func(context.Context, call, int) (histupdate.Result, error) { return fail(err) }
			wantError(t, h.run(), err, "完成 0 项，未完成 90 项")
			if got := len(h.items.snapshot()); got != 24 {
				t.Errorf("调用 %d 次，期望每轮 3 项共 24 次", got)
			}
			wantWaits(t, h, retryWaits)
		})
	}
	// failing 里的序号（第几次调用）返回不可用，其余成功。
	for name, tc := range map[string]struct {
		failing []int
		waits   []time.Duration
	}{
		"恢复后完成":    {[]int{1, 2, 3, 4, 5, 6}, []time.Duration{time.Minute, 2 * time.Minute}},
		"有进展后间隔重算": {[]int{1, 2, 3, 4, 5, 6, 8, 9, 10}, []time.Duration{time.Minute, 2 * time.Minute, time.Minute}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, stocks(10))
			h.items.fn = func(_ context.Context, _ call, n int) (histupdate.Result, error) {
				if slices.Contains(tc.failing, n) {
					return fail(history.ErrUnavailable)
				}
				return done(1)
			}
			if err := h.run(); err != nil {
				t.Fatal(err)
			}
			wantWaits(t, h, tc.waits)
			// 快速停止不改变类别顺序：恢复后仍先取日线。
			if c := h.items.snapshot()[6]; c.kind != histupdate.KindDay {
				t.Errorf("恢复后的第一项 = %s", key(c))
			}
		})
	}
}

func TestStuckItemsDoNotBlockOthers(t *testing.T) {
	for name, tc := range map[string]struct {
		stuck int
		err   error
	}{
		"不可用":           {3, history.ErrUnavailable},
		"未归类错误":         {3, errors.New("磁盘")},
		"12 项 INTERNAL": {12, internalErr},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, stocks(20))
			succeeded := map[string]bool{}
			h.items.fn = func(_ context.Context, c call, _ int) (histupdate.Result, error) {
				if c.kind == histupdate.KindDay && index(c) < tc.stuck {
					return fail(tc.err)
				}
				succeeded[key(c)] = true
				return done(1)
			}
			wantError(t, h.run(), tc.err, fmt.Sprintf("未完成 %d 项", tc.stuck))
			if len(succeeded) != 60-tc.stuck {
				t.Errorf("其余项应全部完成: %d", len(succeeded))
			}
		})
	}
}

func TestFatalErrorsStopRun(t *testing.T) {
	for _, fatal := range []error{history.ErrBadUsage, history.ErrInvalidRequest, history.ErrClosed} {
		t.Run(fatal.Error(), func(t *testing.T) {
			h := newHarness(t, stocks(5))
			h.items.fn = func(_ context.Context, _ call, n int) (histupdate.Result, error) {
				if n == 2 {
					return fail(fmt.Errorf("查询: %w", fatal))
				}
				return done(1)
			}
			wantError(t, h.run(), fatal, "完成 1 项")
			if got := len(h.items.snapshot()); got != 2 {
				t.Errorf("之后不应再调用: %d 次", got)
			}
			wantWaits(t, h, nil)
		})
	}
}

func TestWaitsForIndexConstituents(t *testing.T) {
	t.Run("同一次运行内补上", func(t *testing.T) {
		h := newHarness(t, nil)
		h.uni.set(false, stocks(1))
		h.clock.onWait = func() { h.uni.set(true, stocks(2)) }
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
		calls := h.items.snapshot()
		if len(calls) != 6 || calls[0].waits != 0 || calls[3].sym != "600001.SH" || calls[3].waits != 1 {
			t.Errorf("应先取自选，成分股到达后补上: %+v", calls)
		}
	})
	t.Run("一直未知", func(t *testing.T) {
		h := newHarness(t, nil)
		h.uni.set(false, stocks(1))
		wantError(t, h.run(), nil, "成分股未知")
		wantWaits(t, h, retryWaits)
		if got := len(h.items.snapshot()); got != 3 {
			t.Errorf("自选的三项应各取一次: %d", got)
		}
	})
}

func TestPendingIsNotFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		pendingBelow int // 序号小于它的 5 分钟线待查
		warns        bool
	}{"没有一项到目标日": {2, true}, "有一项到了": {1, false}} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, stocks(2))
			h.items.fn = func(_ context.Context, c call, _ int) (histupdate.Result, error) {
				if c.kind == histupdate.Kind5Min && index(c) < tc.pendingBelow {
					return pending()
				}
				return done(1)
			}
			if err := h.run(); err != nil {
				t.Fatalf("待查不算失败: %v", err)
			}
			if got := len(h.items.snapshot()); got != 6 {
				t.Errorf("每项只应调用一次: %d", got)
			}
			logs := h.logs.String()
			if got := strings.Contains(logs, "来源可能还没发布"); got != tc.warns || strings.Contains(logs, "kind=日线") {
				t.Errorf("警告 = %v，期望 %v（只针对 5 分钟线）:\n%s", got, tc.warns, logs)
			}
		})
	}
}

func TestTargetDayComesFromSchedule(t *testing.T) {
	west := time.FixedZone("-10", -10*60*60)
	for name, tc := range map[string]struct {
		scheduled time.Time
		want      civil.Date
	}{
		"UTC":  {at(5, 20, 0).UTC(), mar(5)},
		"其他时区": {time.Date(2027, time.March, 5, 12, 0, 0, 0, west), mar(6)},
		"跨过午夜": {at(5, 20, 0), mar(5)},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, stocks(2))
			h.clock.now = at(5, 23, 59).Add(30 * time.Second)
			h.items.fn = func(_ context.Context, _ call, n int) (histupdate.Result, error) {
				if n <= 3 {
					return fail(history.ErrUnavailable)
				}
				return done(1)
			}
			if err := h.Run(ctx, scheduled(tc.scheduled)); err != nil {
				t.Fatal(err)
			}
			if h.clock.Now().In(cst).Day() != 6 {
				t.Fatalf("测试前提：运行应已跨过午夜，当前 %s", h.clock.Now())
			}
			for _, c := range h.items.snapshot() {
				if c.target != tc.want {
					t.Fatalf("目标日 = %s，期望 %s", c.target, tc.want)
				}
			}
		})
	}
}

// ---- 关闭与并发 ----

func startRun(h *harness, c context.Context) <-chan error {
	out := make(chan error, 1)
	go func() { out <- h.Run(c, scheduled(at(5, 20, 0))) }()
	return out
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(failsafe):
		t.Fatal("等待超时")
		panic("unreachable")
	}
}

// closeRunner 关闭并要求在期限内返回。
func closeRunner(t *testing.T, r *Runner) {
	t.Helper()
	c, cancel := context.WithTimeout(ctx, failsafe)
	defer cancel()
	if err := r.Close(c); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestCloseStopsRun(t *testing.T) {
	// blocked 让每次调用停在原地直到 ctx 结束，并报告进入。
	blocked := func(h *harness) <-chan struct{} {
		entered := make(chan struct{}, 8)
		h.items.fn = func(c context.Context, _ call, _ int) (histupdate.Result, error) {
			entered <- struct{}{}
			<-c.Done()
			return fail(c.Err())
		}
		return entered
	}
	t.Run("取数中", func(t *testing.T) {
		h := newHarness(t, stocks(3))
		entered := blocked(h)
		result := startRun(h, ctx)
		receive(t, entered)
		if err := h.run(); !errors.Is(err, errBusy) {
			t.Errorf("同时运行第二次应立即报错: %v", err)
		}
		closeRunner(t, h.Runner)
		if err := receive(t, result); !errors.Is(err, errClosed) {
			t.Errorf("err = %v", err)
		}
		closeRunner(t, h.Runner) // 可重复调用
		if err := h.run(); !errors.Is(err, errClosed) {
			t.Errorf("关闭后运行应立即报错: %v", err)
		}
		if got := len(h.items.snapshot()); got != 1 {
			t.Errorf("调用 %d 次，期望 1", got)
		}
	})
	for name, stop := range map[string]func(*testing.T, *harness, context.CancelFunc){
		"等待重试中关闭": func(t *testing.T, h *harness, _ context.CancelFunc) { closeRunner(t, h.Runner) },
		"等待重试中取消": func(_ *testing.T, _ *harness, cancel context.CancelFunc) { cancel() },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, stocks(3))
			h.clock.manual = true
			h.items.fn = func(context.Context, call, int) (histupdate.Result, error) { return fail(history.ErrUnavailable) }
			c, cancel := context.WithCancel(ctx)
			defer cancel()
			result := startRun(h, c)
			h.clock.waitTimer(t, time.Time{})
			stop(t, h, cancel)
			if err := receive(t, result); !errors.Is(err, errClosed) && !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
		})
	}
	t.Run("期限先到可再次关闭", func(t *testing.T) {
		h := newHarness(t, stocks(1))
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		h.items.fn = func(context.Context, call, int) (histupdate.Result, error) {
			once.Do(func() { close(entered) })
			<-release // 不理会 ctx
			return done(1)
		}
		result := startRun(h, ctx)
		receive(t, entered)
		expired, cancel := context.WithCancel(ctx)
		cancel()
		if err := h.Close(expired); !errors.Is(err, context.Canceled) {
			t.Errorf("Close = %v", err)
		}
		close(release)
		closeRunner(t, h.Runner)
		if err := receive(t, result); !errors.Is(err, errClosed) {
			t.Errorf("err = %v", err)
		}
	})
}

// ---- 配合真实引擎 ----

// lateCalendar 在 known 之前对任何日期都回答未知。
type lateCalendar struct {
	mu    sync.Mutex
	known bool
}

func (c *lateCalendar) IsTradingDay(_ string, d civil.Date) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.known {
		return false, scheduler.ErrOutOfRange
	}
	return d == mar(4) || d == mar(5) || d == mar(8), nil // 3 月 6、7 日休市
}

func (c *lateCalendar) publish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.known = true
}

func TestTaskWithEngine(t *testing.T) {
	if err := Task().Validate(); err != nil {
		t.Fatalf("任务规格不合法: %v", err)
	}
	for name, tc := range map[string]struct {
		startAt       time.Time
		calendarLater bool
	}{
		"交易日 20:00 触发且节假日不触发": {startAt: at(5, 19, 0)},
		"当天错过后补跑":             {startAt: at(5, 21, 0)},
		"日历在 20:00 前到达":       {startAt: at(5, 19, 0), calendarLater: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, stocks(1))
			h.clock.manual, h.clock.now = true, at(5, 19, 0) // 任务在当天 19:00 登记
			st, err := store.Open(ctx, h.dataDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			tasks := scheduler.NewStore(st, audit.New(st, nil), h.clock)
			if err := tasks.Ensure(ctx, Task()); err != nil {
				t.Fatal(err)
			}
			runs := make(chan scheduler.RunInfo, 4)
			reg := scheduler.NewRegistry()
			if err := reg.RegisterHandler(TaskID, func(c context.Context, info scheduler.RunInfo) error {
				err := h.Run(c, info)
				runs <- info
				return err
			}); err != nil {
				t.Fatal(err)
			}
			cal := &lateCalendar{known: !tc.calendarLater}
			eng, err := scheduler.NewEngine(scheduler.Options{Store: tasks, Registry: reg, Calendar: cal, Clock: h.clock})
			if err != nil {
				t.Fatal(err)
			}
			h.clock.AdvanceTo(tc.startAt)
			if err := eng.Start(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := eng.Stop(ctx); err != nil {
					t.Errorf("Stop: %v", err)
				}
			})
			if tc.calendarLater {
				h.clock.waitTimer(t, at(5, 20, 0))
				cal.publish()
				if err := eng.Reload(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if tc.startAt.Before(at(5, 20, 0)) {
				h.clock.waitTimer(t, at(5, 20, 0))
				h.clock.AdvanceTo(at(5, 20, 0))
			}
			if info := receive(t, runs); !info.ScheduledFor.Equal(at(5, 20, 0)) {
				t.Errorf("ScheduledFor = %s", info.ScheduledFor)
			}
			h.clock.waitTimer(t, at(8, 20, 0)) // 下一次直接排到周一
			for _, c := range h.items.snapshot() {
				if c.target != mar(5) {
					t.Errorf("目标日 = %s", c.target)
				}
			}
		})
	}
}

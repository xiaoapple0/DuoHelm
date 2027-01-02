// Package runner 把历史更新接到定时任务上：按名单逐项调用 [histupdate.Updater.Update]，处理重试、提前结束与停机。
// “一项”是一只证券的一类数据。是否已完成、是否支持、从哪天查起都由 Update 判断，本包不读进度。
//
// 一次运行按轮进行，逐项串行，每轮每项最多调用一次。来源整体故障时由两条规则结束本轮：快速停止（连续 3 项不可用或
// 未归类错误）与熔断（连续 10 项出错，含坏响应与带状态码的错误）；没有进展时按 retryWaits 等待后再试。
//
// 非测试代码只经注入的 [scheduler.Clock] 取时间与等待，不启动协程（本包的 TestNoDirectSystemTime）。
package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/histupdate"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

const (
	// TaskID 是任务 ID，也是 handler 名。
	TaskID = "marketdata.history_update"
	// Timeout 是这个任务的运行超时（调度器默认的 5 分钟不够逐只取数）。
	Timeout = 4 * time.Hour

	// maxItemFailures 是一项在一次运行里最多失败的次数。
	maxItemFailures = 2
	// fastStopAfter 与 breakerAfter 是结束本轮的两个连续出错阈值。
	fastStopAfter = 3
	breakerAfter  = 10
)

// retryWaits 是两轮之间依次等待的时长。用完仍没有进展（没有任何成功请求）就放弃本次运行。
var retryWaits = []time.Duration{
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 30 * time.Minute,
}

// kinds 是取数顺序，不是 [histupdate.Kind] 的数值顺序。
var kinds = []histupdate.Kind{histupdate.KindDay, histupdate.KindAdjustFactor, histupdate.Kind5Min}

var (
	errClosed = errors.New("runner: 历史行情更新已关闭")
	errBusy   = errors.New("runner: 已有一次历史行情更新在进行")
)

// Items 由 [*histupdate.Updater] 满足，测试用假实现。
type Items interface {
	Update(ctx context.Context, sym marketdata.Symbol, kind histupdate.Kind, target civil.Date) (histupdate.Result, error)
}

var _ Items = (*histupdate.Updater)(nil)

// Universe 由 [*universe.Service] 满足。
type Universe interface {
	Current() (universe.Snapshot, <-chan struct{})
}

var _ Universe = (*universe.Service)(nil)

// Options 是 [New] 的参数。
type Options struct {
	Items    Items           // 必填
	Universe Universe        // 必填
	Clock    scheduler.Clock // nil 用 scheduler.SystemClock
	Logger   *slog.Logger    // nil 用 slog.Default()
}

// Runner 执行历史行情更新任务。零值不可用，用 [New] 构造。同一时间只允许一次运行。
type Runner struct {
	items    Items
	universe Universe
	clock    scheduler.Clock
	log      *slog.Logger

	mu     sync.Mutex // 只保护下面三个字段；持有时不调用 Items，也不等待
	closed bool
	cancel context.CancelCauseFunc // 正在进行的运行；没有时为 nil
	done   chan struct{}           // 正在进行的运行返回时关闭；没有时为 nil
}

// New 构造 Runner。
func New(o Options) (*Runner, error) {
	if o.Items == nil || o.Universe == nil {
		return nil, errors.New("runner: Items 与 Universe 不能为空")
	}
	r := &Runner{items: o.Items, universe: o.Universe, clock: o.Clock, log: o.Logger}
	if r.clock == nil {
		r.clock = scheduler.SystemClock
	}
	if r.log == nil {
		r.log = slog.Default()
	}
	return r, nil
}

// Task 返回任务规格：每个交易日 20:00，当天内错过时补跑。
func Task() scheduler.Task {
	return scheduler.Task{
		ID: TaskID, Handler: TaskID, Enabled: true,
		Trigger: scheduler.TradingDayAt{Exchange: "sse", At: civil.TimeOfDay{Hour: 20}},
		Misfire: scheduler.MisfireRunUntil{Deadline: civil.TimeOfDay{Hour: 23, Minute: 59, Second: 59}},
	}
}

// Run 执行一次更新，签名即 [scheduler.HandlerFunc]。目标日是 run.ScheduledFor 的上海日期，运行过了午夜也不变。
// 按最后一轮读到的名单，全部项都有结论且成分股已知时返回 nil，否则返回写明完成数、未完成数与第一个原因的错误。
func (r *Runner) Run(ctx context.Context, run scheduler.RunInfo) error {
	ctx, release, err := r.begin(ctx)
	if err != nil {
		return err
	}
	defer release()
	loc, err := scheduler.Location()
	if err != nil {
		return err
	}
	s := &session{r: r, target: civil.DateOf(run.ScheduledFor.In(loc)), items: map[item]*itemState{}, trips: map[histupdate.Kind]int{}}
	snap, stop := s.run(ctx)
	return s.finish(snap, stop)
}

func (r *Runner) begin(parent context.Context) (context.Context, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.closed:
		return nil, nil, errClosed
	case r.done != nil:
		return nil, nil, errBusy
	}
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	r.cancel, r.done = cancel, done
	return ctx, func() {
		cancel(nil)
		r.mu.Lock()
		r.cancel, r.done = nil, nil
		r.mu.Unlock()
		close(done)
	}, nil
}

// Close 取消正在进行的运行并等它返回，之后 Run 立即返回错误。可重复调用；ctx 先结束时返回错误。
func (r *Runner) Close(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	cancel, done := r.cancel, r.done
	r.mu.Unlock()
	if done == nil {
		return nil
	}
	cancel(errClosed)
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("runner: 等待正在进行的历史行情更新返回: %w", ctx.Err())
	}
}

type item struct {
	sym  marketdata.Symbol
	kind histupdate.Kind
}

// itemState 是一项在本次运行里的状态。
type itemState struct {
	outcome     histupdate.State // 非零表示已有结论，不再调用
	failures    int
	unavailable int
	permanent   bool  // 重试不会变好的错误
	err         error // 最近一次错误
}

func (st *itemState) retryable() bool {
	return st.outcome == 0 && !st.permanent && st.failures < maxItemFailures
}

// session 是一次运行的内存状态。
type session struct {
	r       *Runner
	target  civil.Date
	items   map[item]*itemState
	failed  []item                  // 按首次出错的先后
	trips   map[histupdate.Kind]int // 每个类别触发熔断的次数
	rows    int
	revised int
}

// run 逐轮执行，返回最后一轮读到的名单；stop 非 nil 表示整次运行被它提前结束。
func (s *session) run(ctx context.Context) (universe.Snapshot, error) {
	idle := 0 // 没有进展时已经等待的次数
	for {
		snap, _ := s.r.universe.Current()
		progressed, stop := s.round(ctx, snap)
		if stop != nil || (snap.IndexReady && len(s.todo(snap)) == 0) {
			return snap, stop
		}
		if progressed {
			idle = 0
		}
		if idle == len(retryWaits) {
			return snap, nil
		}
		if err := s.wait(ctx, retryWaits[idle]); err != nil {
			return snap, err
		}
		idle++
	}
}

// todo 返回本轮要取的项。顺序：所属类别熔断次数少的在前，该项出错次数少的在前，再按类别与代码。
func (s *session) todo(snap universe.Snapshot) []item {
	var out []item
	for _, sym := range snap.All {
		for _, kind := range kinds {
			it := item{sym, kind}
			if st := s.items[it]; st == nil || st.retryable() {
				out = append(out, it)
			}
		}
	}
	errorsOf := func(it item) int {
		if st := s.items[it]; st != nil {
			return st.failures + st.unavailable
		}
		return 0
	}
	slices.SortFunc(out, func(a, b item) int {
		return cmp.Or(
			cmp.Compare(s.trips[a.kind], s.trips[b.kind]),
			cmp.Compare(errorsOf(a), errorsOf(b)),
			cmp.Compare(slices.Index(kinds, a.kind), slices.Index(kinds, b.kind)),
			cmp.Compare(a.sym.String(), b.sym.String()),
		)
	})
	return out
}

// round 执行一轮。progressed 表示本轮至少有一次成功请求（来源确实答复了）；stop 非 nil 时结束整次运行。
func (s *session) round(ctx context.Context, snap universe.Snapshot) (progressed bool, stop error) {
	fast, broad := 0, 0 // 快速停止与熔断的连续计数
	for _, it := range s.todo(snap) {
		if ctx.Err() != nil {
			return progressed, context.Cause(ctx)
		}
		res, err := s.r.items.Update(ctx, it.sym, it.kind, s.target)
		st := s.items[it]
		if st == nil {
			st = &itemState{}
			s.items[it] = st
		}
		if err == nil {
			st.outcome = res.State
			s.rows += res.Rows
			s.revised += res.Revised
			// 不支持与 Rows 为 0 的完成通常没有发请求，不能当作来源恢复的证据。复权因子查询成功但返回 0 条时
			// 也是 Rows 为 0，本包分不清，同样不算成功请求：偏差只影响本轮（可能提前结束或多等一会）。
			if res.State == histupdate.StatePending || (res.State == histupdate.StateDone && res.Rows > 0) {
				progressed, fast, broad = true, 0, 0
			}
			continue
		}
		if ctx.Err() != nil {
			return progressed, context.Cause(ctx)
		}
		if st.err == nil {
			s.failed = append(s.failed, it)
		}
		st.err = err
		switch {
		case errors.Is(err, history.ErrClosed), errors.Is(err, history.ErrDailyLimit),
			errors.Is(err, history.ErrBadUsage), errors.Is(err, history.ErrInvalidRequest):
			return progressed, err
		case errors.Is(err, history.ErrUnavailable):
			st.unavailable++
			fast++
			broad++
		case errors.Is(err, histupdate.ErrInvalid), errors.Is(err, histupdate.ErrCorrupt):
			st.permanent = true
		default:
			st.failures++
			broad++
			// 来源对这一项给出了明确答复（坏响应或状态码），快速停止清零；熔断照常累计。
			if _, coded := status.FromError(err); coded || errors.Is(err, histupdate.ErrBadResponse) {
				fast = 0
			} else {
				fast++
			}
		}
		if broad >= breakerAfter {
			s.trips[it.kind]++ // 下一轮这一类排到其他类别后面
			break
		}
		if fast >= fastStopAfter {
			break
		}
	}
	return progressed, nil
}

// wait 经注入的时钟等待 d，运行被取消或关闭时立即返回原因。
func (s *session) wait(ctx context.Context, d time.Duration) error {
	timer := s.r.clock.NewTimer(s.r.clock.Now().Add(d))
	defer timer.Stop()
	select {
	case <-timer.C():
	case <-ctx.Done():
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return nil
}

// finish 记录结果日志（只有数量，不含行情内容）并给出运行的返回值。
func (s *session) finish(snap universe.Snapshot, stop error) error {
	total := len(snap.All) * len(kinds)
	count := map[histupdate.State]int{}
	for _, sym := range snap.All {
		for _, kind := range kinds {
			if st := s.items[item{sym, kind}]; st != nil {
				count[st.outcome]++
			}
		}
	}
	done, pending, unsupported := count[histupdate.StateDone], count[histupdate.StatePending], count[histupdate.StateUnsupported]
	finished := done + pending + unsupported
	s.r.log.Info("历史行情更新结束", "target", s.target.String(), "done", done, "pending", pending,
		"unsupported", unsupported, "unfinished", total-finished, "rows", s.rows, "revised_factors", s.revised)
	for _, kind := range []histupdate.Kind{histupdate.KindDay, histupdate.Kind5Min} {
		var waiting, reached int
		for it, st := range s.items {
			switch {
			case it.kind != kind:
			case st.outcome == histupdate.StatePending:
				waiting++
			case st.outcome == histupdate.StateDone:
				reached++
			}
		}
		if waiting > 0 && reached == 0 {
			s.r.log.Warn("没有任何证券取到目标日的数据，来源可能还没发布", "kind", kind.String(), "target", s.target.String(), "pending", waiting)
		}
	}
	if snap.IndexReady && finished == total {
		return nil
	}
	reason := stop
	for _, it := range s.failed {
		if reason != nil {
			break
		}
		if st := s.items[it]; st.outcome == 0 {
			reason = st.err
		}
	}
	if reason == nil {
		reason = errors.New("沪深 300 成分股未知")
	}
	return fmt.Errorf("runner: 历史行情更新未完成（完成 %d 项，未完成 %d 项），第一个原因: %w", finished, total-finished, reason)
}

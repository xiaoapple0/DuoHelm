// Package backfill 补齐当天缺少的 1 分钟 K 线：查出盘中行情账本里的缺口，向实时行情插件查询，只把缺的分钟写回
// 行情库。非测试代码不导入 supervisor 与 api，插件连接由调用方注入；不写审计、不发事件、不注册调度任务。契约见
// docs/subsystems/marketdata.md 的“当天 K 线补缺”。
//
// [Fetcher] 是查询当天 1 分钟线的唯一入口；[Service] 用一个协程按“轮”找出缺口并补上。协程自己的状态只由它访问，
// 读账本时短暂取盘中行情服务的锁，读写库与查询都在锁外。不能做成调度任务（同一触发时刻只运行一次），也不能放进
// 盘中行情服务的主循环（一次查询可能要几分钟，会堵住接收）。
package backfill

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/intraday"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// 查询间隔与重试。所有等待都按“轮”计数、不记具体时刻：系统时间被改不会让它多等。每次醒来算一轮，没有账本或因
// 整体故障跳过的也算。
const (
	// roundPeriod 是一轮结束到下一轮开始的间隔。
	roundPeriod = 30 * time.Second
	// dataDelay 是分钟结束后给来源留出的更新时间，满了才查。没有实测。
	dataDelay = 30 * time.Second
	// spacing 是查询成功后同一只证券至少隔的轮数：缺口每分钟增加时，冷清的证券否则每分钟查一次。
	spacing = 10
	// 连续第 2 次、第 3 次及以后没补齐时隔的轮数（第 1 次用 spacing）。第 3 次起还要有新的缺口才查。
	secondMissSpacing = 20
	laterMissSpacing  = 60
	// 失败按 1、2、4、8 轮退避，之后每 maxBackoff 轮一次。整体故障用同一组间隔。
	maxBackoff = 10
	// faultLimit 是一轮里视为整体故障的连续失败只数。
	faultLimit = 3
	// writeTimeout 是一次写库的上限。
	writeTimeout = 5 * time.Second
)

// Ledger 是补缺用到的当日账本查询，*intraday.Service 直接满足。
type Ledger interface {
	Book() (intraday.BookView, error)
	Gaps(context.Context, marketdata.Symbol) (civil.Date, []time.Time, error)
}

// Source 是取当天 1 分钟线的入口，*[Fetcher] 直接满足。
type Source interface {
	Fetch(context.Context, marketdata.Symbol, civil.Date) ([]marketdata.Bar, error)
}

// Bars 是补缺写库用到的方法，*barstore.Store 直接满足。
type Bars interface {
	PutMinuteBars(context.Context, barstore.Status, []marketdata.Bar) error
}

// Options 是 [New] 的参数。
type Options struct {
	// Book、Fetcher、Bars 必填。
	Book    Ledger
	Fetcher Source
	Bars    Bars
	// Clock 为 nil 时用 [scheduler.SystemClock]。
	Clock scheduler.Clock
	// Logger 为 nil 时用 slog.Default()。
	Logger *slog.Logger
}

// symbolState 是一只证券的查询记录。按证券记录，不按分钟记录。
type symbolState struct {
	failures int            // 连续失败次数
	misses   int            // 连续“没补齐”的次数
	missed   map[int64]bool // 上次没补齐的分钟（开始时刻的 Unix 秒）
	wait     int            // 还要等几轮
	queried  bool           // 清零之后成功查过
	// complete 表示定稿后这只证券不会再有可查的缺口，直到清零前不再读库。
	complete    bool
	activeSince time.Time // 最近一次看到的非零生效时刻
}

// outcome 是处理一只证券的结果。
type outcome int

const (
	proceed  outcome = iota // 缺口读到了，继续处理
	skipped                 // 没有查询，或结果与这只证券无关
	filled                  // 查询成功
	failed                  // 查询、校验、读缺口或写入失败
	endRound                // 账本没有了或换了一天：结束这一轮
)

// roundStats 是一轮补缺的数量。
type roundStats struct{ symbols, minutes, absent int }

// Service 是补缺服务。零值不可用，用 [New] 构造；Start 与 Close 可并发调用。
type Service struct {
	book    Ledger
	fetcher Source
	bars    Bars
	clock   scheduler.Clock
	logger  *slog.Logger

	ctx         context.Context // Close 时取消：进行中的查询与读库
	cancel      context.CancelFunc
	writeCtx    context.Context // Close 不立即取消写入，传入的 ctx 结束时才取消
	cancelWrite context.CancelFunc
	done        chan struct{}

	mu               sync.Mutex
	started, closing bool

	// 以下只由主协程访问。
	date      civil.Date // 状态所属的账本日期
	final     bool       // 已经按定稿清零过
	states    map[marketdata.Symbol]*symbolState
	faults    int // 连续整体故障次数
	faultWait int // 整体故障还要等几轮
	failing   bool
	// warned、recovered 是最近一次记“开始失败”“恢复”日志的日期，同一天各只记一条。
	warned, recovered civil.Date

	// trace 供测试同步：每轮结束、定时器建好之后调用。生产为 nil。
	trace func()
}

// New 构造服务，不启动协程。
func New(o Options) (*Service, error) {
	if o.Book == nil || o.Fetcher == nil || o.Bars == nil {
		return nil, errors.New("backfill: Book、Fetcher 与 Bars 不能为空")
	}
	s := &Service{
		book: o.Book, fetcher: o.Fetcher, bars: o.Bars, clock: o.Clock, logger: o.Logger,
		done: make(chan struct{}), states: map[marketdata.Symbol]*symbolState{},
	}
	if s.clock == nil {
		s.clock = scheduler.SystemClock
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.writeCtx, s.cancelWrite = context.WithCancel(context.Background())
	return s, nil
}

// Start 启动协程后立即返回。只能调用一次。
func (s *Service) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closing:
		return errors.New("backfill: 服务已关闭")
	case s.started:
		return errors.New("backfill: 服务只能 Start 一次")
	}
	s.started = true
	go s.run()
	return nil
}

// Close 取消进行中的查询（结果丢弃）并等协程退出；正在进行的写入最多等到 ctx 结束。可重复调用，没有 Start 过也
// 可以调用。
func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	started := s.started
	s.mu.Unlock()
	s.cancel()
	if !started {
		return nil
	}
	select {
	case <-s.done:
	case <-ctx.Done():
		select {
		case <-s.done:
		default:
			s.cancelWrite()
			return fmt.Errorf("backfill: 等待协程退出: %w", ctx.Err())
		}
	}
	return nil
}

func (s *Service) run() {
	defer close(s.done)
	defer s.cancelWrite()
	for s.ctx.Err() == nil {
		s.round()
		timer := s.clock.NewTimer(s.clock.Now().Add(roundPeriod))
		if s.trace != nil {
			s.trace()
		}
		select {
		case <-timer.C():
		case <-s.ctx.Done():
			timer.Stop()
		}
	}
}

// now 返回不带单调时钟读数的北京时间。账本是否是今天、分钟是否走完都按它判断。
func (s *Service) now() time.Time { return s.clock.Now().Round(0).In(beijing) }

// round 走一轮：计数、按账本变化清零、按顺序处理到了查询时间的证券。
func (s *Service) round() {
	for _, st := range s.states {
		st.wait = max(st.wait-1, 0)
	}
	s.faultWait = max(s.faultWait-1, 0)

	view, err := s.book.Book()
	if err != nil {
		return // 没有账本或状态未知
	}
	s.reset(view)
	now := s.now()
	if view.Date != civil.DateOf(now) || s.faultWait > 0 {
		return
	}

	var stats roundStats
	consecutive := 0
	for _, sym := range s.due(view, now) {
		if s.ctx.Err() != nil {
			break
		}
		st := s.states[sym]
		result, err := s.fill(sym, st, &stats)
		if s.ctx.Err() != nil {
			break // 停机取消造成的错误不算失败
		}
		if result == endRound {
			break
		}
		switch result {
		case filled:
			consecutive, s.faults, st.failures = 0, 0, 0
			s.noteRecovered()
		case failed:
			st.failures++
			st.wait = backoff(st.failures)
			s.noteFailed(sym, err)
			consecutive++
		}
		if consecutive >= faultLimit {
			s.faults++
			s.faultWait = backoff(s.faults)
			break
		}
	}
	if stats.minutes > 0 || stats.absent > 0 {
		s.logger.Info("backfill: 补缺", "date", s.date, "symbols", stats.symbols, "minutes", stats.minutes,
			"absent_minutes", stats.absent)
	}
}

// reset 在每轮开始时按账本的变化清零：换了一天清空全部；账本定稿清零全部证券；某只证券的生效时刻变成新的非零值
// （断线后恢复，休眠或时间跳变也一样）清零它。三种情况都同时清零整体故障等待。
func (s *Service) reset(view intraday.BookView) {
	if view.Date != s.date {
		s.date, s.final = view.Date, false
		clear(s.states)
		s.faults, s.faultWait = 0, 0
	}
	if view.Final && !s.final {
		for _, st := range s.states {
			*st = symbolState{activeSince: st.activeSince}
		}
		s.faults, s.faultWait = 0, 0
	}
	s.final = view.Final
	for _, sym := range view.Symbols {
		st := s.states[sym.Symbol]
		if st == nil {
			st = &symbolState{}
			s.states[sym.Symbol] = st
		}
		if !sym.ActiveSince.IsZero() && !sym.ActiveSince.Equal(st.activeSince) {
			*st = symbolState{activeSince: sym.ActiveSince}
			s.faults, s.faultWait = 0, 0
		}
	}
}

// due 返回到了查询时间的证券：先查失败次数少的，次数相同时先查清零后还没成功查过的，再按名单顺序。不读缺口。
func (s *Service) due(view intraday.BookView, now time.Time) []marketdata.Symbol {
	var out []marketdata.Symbol
	for _, sym := range view.Symbols {
		if st := s.states[sym.Symbol]; st.wait == 0 && !st.complete && eligible(view.Final, sym, now) {
			out = append(out, sym.Symbol)
		}
	}
	rank := func(sym marketdata.Symbol) int {
		st := s.states[sym]
		r := 2 * st.failures
		if st.queried {
			r++
		}
		return r
	}
	slices.SortStableFunc(out, func(a, b marketdata.Symbol) int { return cmp.Compare(rank(a), rank(b)) })
	return out
}

// eligible 报告一只证券现在能不能补。账本已定稿时全部可以，包括从未生效的；盘中只补已生效的，并等恢复时正在走的
// 那一分钟走完，一次查询补齐整段缺口。
func eligible(final bool, sym intraday.SymbolState, now time.Time) bool {
	if final {
		return true
	}
	return sym.Active && settled(sym.ActiveSince.Truncate(time.Minute), now)
}

// settled 报告 start 起的那一分钟是否已经结束满 dataDelay。
func settled(start, now time.Time) bool { return !now.Before(start.Add(time.Minute + dataDelay)) }

// requestable 去掉还不能补的分钟：没走完或刚走完的；14:59 含收盘价，账本定稿后才补。
func requestable(gaps []time.Time, final bool, now time.Time) []time.Time {
	var out []time.Time
	for _, start := range gaps {
		at := start.In(beijing)
		if settled(start, now) && (final || at.Hour() != 14 || at.Minute() != 59) {
			out = append(out, start)
		}
	}
	return out
}

// fill 处理一只证券：请求发出前固定请求集合，查询后只写“请求集合 ∩ 重新取到的缺口 ∩ 返回的分钟”。查询可能要
// 几分钟，期间新出现的缺口即使已经返回也不写：发出请求时那一分钟可能还没走完，写成已校正后当天不会再补。
func (s *Service) fill(sym marketdata.Symbol, st *symbolState, stats *roundStats) (outcome, error) {
	view, err := s.book.Book()
	now := s.now()
	if err != nil || view.Date != s.date || view.Date != civil.DateOf(now) {
		return endRound, nil
	}
	i := slices.IndexFunc(view.Symbols, func(v intraday.SymbolState) bool { return v.Symbol == sym })
	if i < 0 || !eligible(view.Final, view.Symbols[i], now) {
		return skipped, nil
	}
	gaps, result, err := s.gaps(sym)
	if result != proceed {
		return result, err
	}
	if view.Final && len(gaps) == 0 {
		st.complete = true
		return skipped, nil
	}
	request := requestable(gaps, view.Final, now)
	if len(request) == 0 {
		return skipped, nil
	}
	if st.misses >= 3 && within(request, st.missed) {
		// 定稿后缺口只会减少，以后也不会出现新的分钟。
		st.complete = view.Final && within(gaps, st.missed)
		return skipped, nil
	}

	bars, err := s.fetcher.Fetch(s.ctx, sym, view.Date)
	if err != nil {
		return failed, err
	}
	if after, err := s.book.Book(); err != nil || after.Date != view.Date {
		return endRound, nil // 丢弃结果
	}
	if gaps, result, err = s.gaps(sym); result != proceed {
		return result, err
	}

	returned := make(map[int64]marketdata.Bar, len(bars))
	for _, b := range bars {
		returned[b.Start.Unix()] = b
	}
	still := make(map[int64]bool, len(gaps))
	for _, start := range gaps {
		still[start.Unix()] = true
	}
	var write []marketdata.Bar
	absent := map[int64]bool{}
	for _, start := range request {
		key := start.Unix()
		if !still[key] {
			continue // 查询期间已经有数据了
		}
		if b, ok := returned[key]; ok {
			write = append(write, b)
		} else {
			absent[key] = true
		}
	}
	if s.ctx.Err() != nil {
		return skipped, nil // 停机：丢弃结果
	}
	if len(write) > 0 {
		wctx, cancel := context.WithTimeout(s.writeCtx, writeTimeout)
		defer cancel()
		if err := s.bars.PutMinuteBars(wctx, barstore.StatusCorrected, write); err != nil {
			return failed, fmt.Errorf("backfill: 写入 1 分钟线: %w", err)
		}
		stats.symbols++
		stats.minutes += len(write)
	}
	stats.absent += len(absent)

	st.queried = true
	if len(absent) == 0 {
		st.misses, st.missed, st.wait = 0, nil, spacing
		return filled, nil
	}
	st.misses++
	st.missed = absent
	switch st.misses {
	case 1:
		st.wait = spacing
	case 2:
		st.wait = secondMissSpacing
	default:
		st.wait = laterMissSpacing
	}
	return filled, nil
}

// gaps 读一只证券的缺口。result 不是 proceed 时这只证券到此为止；只有 failed 带错误：读库失败是“未知”，按失败
// 重试，不当作没有缺口。
func (s *Service) gaps(sym marketdata.Symbol) (gaps []time.Time, result outcome, err error) {
	date, gaps, err := s.book.Gaps(s.ctx, sym)
	switch {
	case errors.Is(err, intraday.ErrNotSubscribed):
		return nil, skipped, nil // 刚被移出名单
	case errors.Is(err, intraday.ErrNoSession), errors.Is(err, intraday.ErrUnknown):
		return nil, endRound, nil
	case err != nil:
		return nil, failed, err
	case date != s.date:
		return nil, endRound, nil
	}
	return gaps, proceed, nil
}

// within 报告 starts 是否都在 set 里。
func within(starts []time.Time, set map[int64]bool) bool {
	return !slices.ContainsFunc(starts, func(t time.Time) bool { return !set[t.Unix()] })
}

// backoff 返回第 n 次连续失败后等的轮数：1、2、4、8，之后 maxBackoff。
func backoff(n int) int {
	if n > 4 {
		return maxBackoff
	}
	return 1 << (n - 1)
}

func (s *Service) noteFailed(sym marketdata.Symbol, err error) {
	if s.failing {
		return
	}
	s.failing = true
	if s.warned != s.date {
		s.warned = s.date
		s.logger.Warn("backfill: 补缺失败，之后按轮退避重试", "date", s.date, "symbol", sym, "error", err)
	}
}

func (s *Service) noteRecovered() {
	if !s.failing {
		return
	}
	s.failing = false
	if s.recovered != s.date {
		s.recovered = s.date
		s.logger.Info("backfill: 补缺查询已恢复", "date", s.date)
	}
}

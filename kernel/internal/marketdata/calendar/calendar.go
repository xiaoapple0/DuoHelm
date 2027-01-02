// Package calendar 保存、更新和查询 A 股交易日历，并实现 [scheduler.Calendar]。
//
// 日历来自历史行情入口（history.Client.ListCalendarDays，实现是 baostock 插件），保存在行情库的
// trading_calendar_day 与 trading_calendar_state 两张表里，只经本包读写。
//
// # 查询
//
// [Service.IsTradingDay] 只读内存里的不可变快照（原子指针），不读库、不等锁：调度引擎在持锁时调用它。
// 交易所只接受 sse 与 szse，两者共用同一份日历（来源只提供一份）。覆盖范围外、本地没有日历、本地日历损坏
// 或读不出来，都返回包装了 [scheduler.ErrOutOfRange] 的错误——“未知”，绝不当作非交易日。
//
// # 更新
//
// [Service.Start] 启动一个独立协程（不是调度任务：日历未知时调度任务本身会被跳过），最多每小时醒一次。
// 取数范围是去年 1 月 1 日（本地日历结束得更早则从其次日起）到明年 12 月 31 日，按“今天及以前年份”与“明年”
// 两段检查：格式问题（非法日期、重复、乱序、超出请求范围）和今年及以前的内容问题整份拒绝；明年的内容问题
// 只丢弃明年整段。写入与合并在一个行情库事务里完成，提交成功后才替换内存快照。
//
// 时间只经 [scheduler.Clock] 取得（guard_test.go 机械检查）；“今天”按北京时间。取到的时间去掉单调时钟读数，
// 一律按墙钟比较：系统时间被改、机器休眠之后，“满 24 小时”仍按日历时间算。
package calendar

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// 本包接受的交易所名称，与调度任务里写的一致。
const (
	ExchangeSSE  = "sse"
	ExchangeSZSE = "szse"
)

// Source 是取交易日历的来源，由 history.Client 实现。错误按 history 包的哨兵区分（见 updater.go 的重试规则）。
type Source interface {
	ListCalendarDays(ctx context.Context, req *historyv1.ListCalendarDaysRequest) (*historyv1.ListCalendarDaysResponse, error)
}

// Options 是 [Open] 的参数。
type Options struct {
	// Market 是保存日历的行情库，必填。
	Market *store.Market
	// Source 是取数来源，必填。它的调用必须响应 ctx 取消。
	Source Source
	// Clock 为 nil 时用 [scheduler.SystemClock]。
	Clock scheduler.Clock
	// Logger 为 nil 时用 slog.Default()。
	Logger *slog.Logger
	// SourceStarting 判断一个取数错误是否只是来源还在启动（daemon 传“插件启动中”）。本进程第一次成功取数之前、
	// 启动后的宽限期内，这类错误只记普通日志、不发缺失告警。为 nil 时一律不算。
	SourceStarting func(error) bool
}

// State 是日历相对今天（北京日期）的状态。
type State string

const (
	// StateMissing 表示今天不在覆盖范围内（含没有可用日历）：交易日任务不会触发。
	StateMissing State = "missing"
	// StateExpiring 表示今天在范围内，但距最后一天不超过 14 天。
	StateExpiring State = "expiring"
	// StateOK 是其余情况。
	StateOK State = "ok"
)

// Status 是 [Service.Status] 的结果。
type Status struct {
	State State
	// First 与 Last 是覆盖范围（含两端），没有可用日历时是零值。
	First, Last civil.Date
	// LastSuccess 是当前这份日历最近一次成功取数的时间，没有可用日历时是零值。
	LastSuccess time.Time
	// LastError 是最近一次读取或取数的错误，之后成功过则为 nil。
	LastError error
}

// Service 是交易日历。零值不可用，用 [Open] 构造；方法可并发调用。
type Service struct {
	market   *store.Market
	source   Source
	starting func(error) bool // Options.SourceStarting，可为 nil
	clock    scheduler.Clock
	logger   *slog.Logger
	loc      *time.Location

	// snap 是当前的不可变快照，nil 表示没有可用日历。
	snap atomic.Pointer[snapshot]

	closing context.Context // Close 时取消
	cancel  context.CancelFunc
	done    chan struct{} // 更新协程退出时关闭

	mu      sync.Mutex // 只保护下面三个字段；持有它时不做任何 I/O
	started bool
	closed  bool
	lastErr error

	upd updaterState // 只由更新协程访问
}

var _ scheduler.Calendar = (*Service)(nil)

// Open 读出本地日历，不联网。本地日历损坏或读取失败不是错误：记警告，全部日期按未知处理。
// 返回错误只表示参数缺失、时区加载失败或 ctx 已结束。
func Open(ctx context.Context, o Options) (*Service, error) {
	if o.Market == nil || o.Source == nil {
		return nil, errors.New("calendar: Market 与 Source 不能为空")
	}
	loc, err := scheduler.Location()
	if err != nil {
		return nil, err
	}
	s := &Service{market: o.Market, source: o.Source, starting: o.SourceStarting, clock: o.Clock, logger: o.Logger, loc: loc, done: make(chan struct{})}
	if s.clock == nil {
		s.clock = scheduler.SystemClock
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	s.closing, s.cancel = context.WithCancel(context.Background())

	stored, err := load(ctx, s.market.DB())
	if ctxErr := ctx.Err(); ctxErr != nil {
		s.cancel()
		return nil, fmt.Errorf("calendar: 读取本地交易日历: %w", ctxErr)
	}
	if err != nil {
		s.logger.Warn("calendar: 读取本地交易日历失败，全部日期按未知处理", "error", err)
		s.lastErr = err
	} else if stored != nil {
		s.snap.Store(stored)
	}
	return s, nil
}

// IsTradingDay 实现 [scheduler.Calendar]。[Service.Close] 之后仍可查询最后一份快照。
func (s *Service) IsTradingDay(exchange string, d civil.Date) (bool, error) {
	if exchange != ExchangeSSE && exchange != ExchangeSZSE {
		return false, fmt.Errorf("calendar: 不支持的交易所 %q（只有 %s 与 %s）", exchange, ExchangeSSE, ExchangeSZSE)
	}
	if !d.IsValid() {
		return false, fmt.Errorf("calendar: 非法日期 %s", d)
	}
	snap := s.snap.Load()
	if snap == nil {
		return false, fmt.Errorf("%w: 本地没有可用的交易日历", scheduler.ErrOutOfRange)
	}
	if !snap.covers(d) {
		return false, fmt.Errorf("%w: %s 不在 [%s, %s] 内", scheduler.ErrOutOfRange, d, snap.first, snap.last)
	}
	return snap.days[d], nil
}

// Start 启动更新协程，只能调用一次。onChange 在快照内容变化后被调用（daemon 传 Engine.Reload）；
// 它返回错误时单独重试、不重新取数，返回 [scheduler.ErrNotRunning] 则不再重试。它必须响应 ctx 取消。
func (s *Service) Start(onChange func(context.Context) error) error {
	if onChange == nil {
		return errors.New("calendar: onChange 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return errors.New("calendar: 日历服务已关闭")
	case s.started:
		return errors.New("calendar: 日历服务只能 Start 一次")
	}
	s.started = true
	s.upd.onChange = onChange
	go s.run()
	return nil
}

// Close 取消取数并等更新协程退出；返回 nil 之后本服务不再取数、写库或调用 onChange。ctx 先结束时返回错误，
// 之后可以再次调用。可重复调用，没有 Start 过也可以调用。
func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true // 之后 Start 一律拒绝
	started := s.started
	s.mu.Unlock()
	s.cancel()
	if !started {
		return nil
	}
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("calendar: 等待更新协程退出: %w", ctx.Err())
	}
}

// Status 返回当前状态。
func (s *Service) Status() Status {
	snap := s.snap.Load()
	st := Status{State: stateOf(snap, s.today(s.now())), LastError: s.lastError()}
	if snap != nil {
		st.First, st.Last, st.LastSuccess = snap.first, snap.last, snap.updatedAt
	}
	return st
}

// now 返回不带单调时钟读数的当前时间，包内取时间只经这里。两个都带单调读数的时间只按单调时钟比较：系统时间
// 被调回时看不出来，Linux、macOS 休眠的时长也不算在内。
func (s *Service) now() time.Time { return s.clock.Now().Round(0) }

// today 返回 t 对应的北京日期。
func (s *Service) today(t time.Time) civil.Date { return civil.DateOf(t.In(s.loc)) }

func (s *Service) lastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

func (s *Service) setLastError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastErr = err
}

// Package intraday 在盘中订阅实时行情，把快照合成 1 分钟 K 线并实时落库。非测试代码不导入 supervisor、history
// 与 api，订阅流的打开方式由调用方注入；不写审计、不发事件、不注册调度任务。契约见 docs/subsystems/marketdata.md
// 的“盘中行情”。
//
// # 协程与锁
//
// 主循环是唯一修改状态的协程。每次连接另有两个协程：打开并接收、发送。mu 只保护内存状态，供主循环与查询接口
// 使用；持有它时不读写库、不发 RPC、不等待协程。主循环每一轮最多处理一个事件、做一步读写，每一步之前重新取
// 时间，读写慢不会让它把自己的停顿当成时间跳变。
//
// # 当日账本与中断
//
// 账本绑定一个交易日。定稿之后本服务不再写那一天的数据。中断时刻取最后确知正常的时刻，不是发现断线的时刻。
// 订阅流的结束分三种：意外结束对已生效证券报告中断后重连；名单变空按移出名单处理；主动结束（15:05 收盘、Close）
// 不报告中断，已经走完的 K 线照常保存。
//
// # 调用方约束
//
// 停机时必须先 Close 本服务、再停用插件，否则停插件造成的断流会被当作断线、撤销刚走完的那一分钟。
//
// 补缺服务 backfill 经 [Service.Book] 与 [Service.Gaps] 读当日账本。它依赖两件事：15:05 之后才启动也建一份已定稿
// 的账本；从未生效的证券也给出全天缺口。
package intraday

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/kline"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

const (
	exchange   = "sse"           // 两市共用一份日历
	ioTimeout  = 5 * time.Second // 单次读写库的上限
	tickPeriod = time.Second     // 账本未定稿时的检查间隔
	idlePeriod = time.Minute     // 空闲时最多每分钟看一次时间：不设很长的定时器，休眠醒来也能及时开始
)

// errDateBehind 是日期倒退挂起时 [Status] 给出的原因。
var errDateBehind = errors.New("intraday: 系统日期早于账本日期，请核对系统时间；日期确实无误时重启内核")

// Universe 是名单来源，由 *universe.Service 实现。
type Universe interface {
	Current() (universe.Snapshot, <-chan struct{})
}

// Options 是 [New] 的参数。
type Options struct {
	// Open 等插件可用并打开一条订阅流；ctx 结束时流也结束。必填。
	Open func(ctx context.Context) (Stream, error)
	// Universe、Calendar、Bars 必填。
	Universe Universe
	Calendar scheduler.Calendar
	Bars     Bars
	// Clock 为 nil 时用 [scheduler.SystemClock]。
	Clock scheduler.Clock
	// Logger 为 nil 时用 slog.Default()。
	Logger *slog.Logger
}

// Phase 是今天的阶段。账本日期可能是上一个交易日，例如周六阶段是空闲、账本日期是周五。
type Phase int

// 全部阶段。
const (
	PhaseIdle            Phase = iota // 空闲
	PhaseCalendarUnknown              // 日历未知
	PhaseRunning                      // 运行中（含 15:05 之后的最后写入）
	PhaseClosed                       // 已收盘
)

// String 返回阶段的中文名。
func (p Phase) String() string {
	switch p {
	case PhaseIdle:
		return "空闲"
	case PhaseCalendarUnknown:
		return "日历未知"
	case PhaseRunning:
		return "运行中"
	case PhaseClosed:
		return "已收盘"
	}
	return "无效阶段"
}

// Status 是 [Service.Status] 的结果。
type Status struct {
	Phase        Phase
	Date         civil.Date // 账本日期，没有账本时是零值
	Final        bool       // 账本是否已定稿
	StreamOpen   bool
	Connections  []ConnectionStatus
	Wanted       int // 要订阅的数量
	Active       int // 已生效的数量
	IndexKnown   bool
	LastSnapshot time.Time // 最后收到快照的时刻
	Unsaved      int       // 未落库的根数
	LastError    error     // 最近一次错误
}

// stage 是账本所处的步骤。
type stage int

const (
	stageRun       stage = iota // 订阅中
	stageFinish                 // 15:05 收尾：流已关闭，最后写入重试到 15:10
	stageRollover               // 给前一天收尾：每批只写一次
	stageSuspended              // 系统日期早于账本日期
	stageDone                   // 已定稿
)

// summaryJob 分步计算缺口汇总：每步读一只证券。
type summaryJob struct {
	date       civil.Date
	symbols    []marketdata.Symbol
	next       int
	finalize   bool // 汇总之后给账本定稿
	indexKnown bool

	securities, minutes, never, failed int
}

// Service 是盘中行情服务。零值不可用，用 [New] 构造；方法可并发调用。
type Service struct {
	open     func(context.Context) (Stream, error)
	universe Universe
	calendar scheduler.Calendar
	bars     Bars
	clock    wallClock
	logger   *slog.Logger

	stop      chan struct{}
	done      chan struct{}
	runCtx    context.Context // Close 时取消：进行中的读写（流不从它派生，见 startLink）
	cancelRun context.CancelFunc

	// mu 保护下面的字段；除 started、closing、closeCtx 外只由主循环修改。
	mu       sync.Mutex
	started  bool
	closing  bool
	closeCtx context.Context
	book     *book
	stage    stage
	sess     session
	link     *link
	phase    Phase
	lastErr  error
	last     time.Time // 主循环最近一次处理的时刻

	// 以下只由主循环访问；closeErr 在 done 关闭后才被读取。
	closeErr error
	retired  []*link
	inHand   *streamEvent // 已从通道取出、还没处理的事件
	list     universe.Snapshot
	changed  <-chan struct{}
	timer    scheduler.Timer
	timerAt  time.Time
	writing  bool
	written  bool // 收尾后至少尝试过一次写入
	retryAt  time.Time
	retry    time.Duration // 写入失败后的当前间隔，0 表示没有在失败
	summary  *summaryJob
	warned   map[string]string
	rates    map[string]*rateLimit

	// trace 供测试同步主循环：处理完一类事件、或即将阻塞（"rest"）时调用。生产为 nil。
	trace func(string)
}

type rateLimit struct {
	at    time.Time
	count int
}

// New 构造服务，不启动任何协程。
func New(o Options) (*Service, error) {
	if o.Open == nil || o.Universe == nil || o.Calendar == nil || o.Bars == nil {
		return nil, errors.New("intraday: Open、Universe、Calendar 与 Bars 不能为空")
	}
	s := &Service{
		open: o.Open, universe: o.Universe, calendar: o.Calendar, bars: o.Bars, clock: wallClock{o.Clock}, logger: o.Logger,
		stop: make(chan struct{}), done: make(chan struct{}), warned: map[string]string{}, rates: map[string]*rateLimit{},
	}
	if s.clock.c == nil {
		s.clock.c = scheduler.SystemClock
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	s.runCtx, s.cancelRun = context.WithCancel(context.Background())
	return s, nil
}

// Start 启动主循环后立即返回，不等行情。只能调用一次。
func (s *Service) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closing:
		return errors.New("intraday: 服务已关闭")
	case s.started:
		return errors.New("intraday: 服务只能 Start 一次")
	}
	s.started = true
	go s.run()
	return nil
}

// Close 按“主动结束”收尾并等主循环退出：已经走完的完整 K 线会写入，不当作断线。进行中的写入被取消，再在 ctx 内
// 写一次，失败时返回的错误写明剩余根数。可重复调用，没有 Start 过也可以调用。
func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	if !s.closing {
		s.closing, s.closeCtx = true, ctx
		close(s.stop)
		s.cancelRun()
	}
	started := s.started
	s.mu.Unlock()
	if !started {
		return nil
	}
	select {
	case <-s.done:
	case <-ctx.Done():
		select {
		case <-s.done:
		default:
			return fmt.Errorf("intraday: 等待主循环退出: %w", ctx.Err())
		}
	}
	return s.closeErr
}

// Status 返回当前状态的副本。
func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Phase: s.phase, LastError: s.lastErr}
	b := s.book
	if b == nil {
		return st
	}
	st.Date, st.Final, st.IndexKnown = b.date, b.final, b.indexKnown
	st.Wanted, st.Active, st.Unsaved = len(b.want), b.activeCount(), len(b.w.pending)
	st.LastSnapshot = s.sess.lastRecv
	st.StreamOpen = s.link != nil && s.link.opened
	if s.sess.status != nil {
		st.Connections = slices.Clone(s.sess.status.connections)
	}
	return st
}

// noBook 返回没有账本时的错误。调用方持有 s.mu。
func (s *Service) noBook() error {
	// 还没有处理过任何时刻（没有 Start）与日历未知都是“未知”，不是“现在没有”。
	if s.last.IsZero() || s.phase == PhaseCalendarUnknown {
		return ErrUnknown
	}
	return ErrNoSession
}

// lookup 返回账本里的一只证券。调用方持有 s.mu。
func (s *Service) lookup(sym marketdata.Symbol) (*book, *security, error) {
	if s.book == nil {
		return nil, nil, s.noBook()
	}
	sec, err := s.book.lookup(sym)
	return s.book, sec, err
}

// Book 返回当日账本的日期、是否定稿和当前名单的生效状态，包括从未生效的证券。返回的是副本；不读库，也不改变
// 本服务的任何状态。没有账本时的错误与 [Service.Gaps] 相同。
func (s *Service) Book() (BookView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.book == nil {
		return BookView{}, s.noBook()
	}
	return s.book.view(), nil
}

// Quote 返回最新快照和它的状态。只有 [QuoteLive] 的价格可以当作最新价。
func (s *Service) Quote(sym marketdata.Symbol) (Quote, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, sec, err := s.lookup(sym)
	if err != nil {
		return Quote{}, err
	}
	return sec.latest(), nil
}

// MinuteBars 返回账本日期和本次运行算出的 1 分钟线（含正在走的）。空不代表当天没有 K 线：要看全天须与库里的合并。
func (s *Service) MinuteBars(sym marketdata.Symbol) (civil.Date, []kline.Bar, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, sec, err := s.lookup(sym)
	if err != nil {
		return civil.Date{}, nil, err
	}
	return b.date, sec.builder.Bars(b.asOf()), nil
}

// Gaps 返回账本日期和已走完但库里缺少（或本次写入后又不可信）的分钟，含放弃写入与不合规丢弃的。刚结束、还没走完
// 的分钟，以及还在待写列表里等重试的分钟（见 [Status] 的 Unsaved）暂时不在其中，不能把“现在没列出”当成“这一分钟
// 没问题”。读库失败时返回错误，不当作没有数据或没有缺口。
func (s *Service) Gaps(ctx context.Context, sym marketdata.Symbol) (civil.Date, []time.Time, error) {
	s.mu.Lock()
	b, sec, err := s.lookup(sym)
	if err != nil {
		s.mu.Unlock()
		return civil.Date{}, nil, err
	}
	q := b.gapQuery(sym, sec, b.asOf())
	s.mu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	stored, err := s.bars.MinuteBars(rctx, q.stored())
	if err != nil {
		return civil.Date{}, nil, fmt.Errorf("intraday: 读取已存的 1 分钟线: %w", err)
	}
	return q.date, q.missing(stored), nil
}

// run 是主循环。
func (s *Service) run() {
	defer close(s.done)
	s.list, s.changed = s.universe.Current()
	s.step(func(time.Time) {})
	for {
		s.closeRetired()
		s.maybeDial()
		// 有读写要做时不阻塞：每轮最多处理一个事件、做一步读写，两者互不饿死。
		work := s.hasWork()
		var idle chan struct{}
		if work {
			idle = make(chan struct{})
			close(idle)
		}
		var events <-chan streamEvent
		if s.link != nil { // s.link 只由本协程修改
			events = s.link.events
		}
		var tick <-chan time.Time
		if !work {
			s.arm()
			s.traced("rest")
		}
		if s.timer != nil {
			tick = s.timer.C()
		}
		select {
		case <-s.stop:
			s.shutdown()
			return
		default:
		}
		select {
		case <-s.stop:
			s.shutdown()
			return
		case ev := <-events:
			s.inHand = &ev
			s.step(func(now time.Time) {
				if e := s.inHand; e != nil { // 收尾可能已经处理掉了
					s.inHand = nil
					s.handle(*e, now)
				}
			})
			s.traced("event")
		case <-s.changed:
			s.list, s.changed = s.universe.Current()
			s.step(s.applyList)
			s.traced("universe")
		case <-tick:
			s.timer = nil
			s.step(s.tick)
			s.traced("tick")
		case <-idle:
		}
		if work {
			s.work()
		}
	}
}

func (s *Service) traced(kind string) {
	if s.trace != nil {
		s.trace(kind)
	}
}

// step 在锁内先做“取时间、比较日期、检查时间跳变”，再处理一个事件。
func (s *Service) step(fn func(now time.Time)) {
	s.mu.Lock()
	now := s.check()
	fn(now)
	s.mu.Unlock()
	s.closeRetired()
}

func (s *Service) closeRetired() {
	for _, l := range s.retired {
		l.close()
	}
	s.retired = nil
}

// check 取时间，比较日期，日期没变时检查时间跳变，再按 [decide] 推进每日流程。调用方持有 s.mu。
func (s *Service) check() time.Time {
	now := s.clock.now()
	prev := s.last
	s.last = now
	today := dateOf(now)
	b := s.book
	if b != nil && !b.final && b.date == today && s.stage != stageSuspended && dateOf(prev) == today && jumped(prev, now) {
		s.jump(prev, now)
	}
	if b != nil && b.date == today && !prev.IsZero() && dateOf(prev) != today {
		s.applyList(now) // 时间从倒退中回到账本日期：倒退期间的名单变化还没有进账本
	}
	trading, calErr := s.calendar.IsTradingDay(exchange, today)
	in := dayInput{now: now, trading: trading, calErr: calErr}
	if b != nil {
		in.ledger, in.final = b.date, b.final
	}
	switch decide(in) {
	case actIdle:
		s.phase = PhaseIdle
	case actUnknown:
		s.phase, s.lastErr = PhaseCalendarUnknown, calErr
		s.warnOnce("calendar", "", "intraday: 交易日历未知，不订阅实时行情", "error", calErr)
	case actStart:
		s.startBook(today, now)
	case actLate:
		s.lateBook(today, now)
	case actContinue:
		if s.stage == stageSuspended && !now.Before(b.seen) {
			s.resume()
		}
		s.phase = PhaseRunning
		if s.stage == stageSuspended {
			s.phase = PhaseIdle
		}
	case actFinish:
		if s.stage == stageSuspended {
			if now.Before(b.seen) {
				break
			}
			s.resume()
		}
		s.phase = PhaseRunning
		if s.stage == stageRun {
			s.finish(now)
		}
	case actClosed:
		s.phase = PhaseClosed
		if s.lastErr == errDateBehind {
			s.lastErr = nil
		}
	case actRollover:
		if s.stage != stageRollover && s.summary == nil {
			s.rollover()
		}
	case actSuspend:
		s.phase, s.lastErr = PhaseIdle, errDateBehind
		s.warnOnce("date", "", "intraday: 系统日期早于账本日期，时间不可信，暂停接收；请核对系统时间，日期确实无误时重启内核",
			"ledger", b.date, "today", today)
		if !b.final && (s.stage == stageRun || s.stage == stageFinish) {
			s.suspend()
		}
	}
	if b := s.book; b != nil && !b.final && b.date == today && s.stage != stageSuspended {
		b.seen = now
	}
	return now
}

// jump 处理同一天内的墙上时间跳变（休眠过，或系统时间被改）：在当前事件之前完成，不用跳变后的时间归属 K 线。
func (s *Service) jump(prev, now time.Time) {
	affected := 0
	if s.stage == stageRun {
		affected = s.book.jump(prev, now)
		s.jumpSession(now)
	}
	if s.retry > 0 {
		s.retryAt = now.Add(s.retry)
	}
	s.logger.Warn("intraday: 系统时间跳变（休眠或改时间），相关分钟按缺口处理", "from", prev, "to", now, "symbols", affected)
}

// newDay 换上一份新账本并清掉上一天的流程状态。
func (s *Service) newDay(date civil.Date, now time.Time) *book {
	b := newBook(date, now)
	b.setList(s.list, now)
	s.book, s.sess, s.stage = b, newSession(now), stageRun
	s.writing, s.written, s.retry, s.retryAt, s.summary = false, false, 0, time.Time{}, nil
	return b
}

func (s *Service) startBook(date civil.Date, now time.Time) {
	b := s.newDay(date, now)
	s.phase, s.lastErr = PhaseRunning, nil
	s.logger.Info("intraday: 开始接收盘中行情", "date", date, "symbols", len(b.want))
	s.warnIndex(b)
}

// lateBook 在 15:05 之后补建一份已定稿的账本：不打开流、不写库，只计算当天缺口。
func (s *Service) lateBook(date civil.Date, now time.Time) {
	b := s.newDay(date, now)
	b.final, s.stage, s.phase = true, stageDone, PhaseClosed
	s.warnIndex(b)
	s.startSummary(false)
}

func (s *Service) warnIndex(b *book) {
	if !b.indexKnown {
		s.warnOnce("index", "", "intraday: 沪深 300 成分股未知，暂时只订阅自选", "date", b.date)
	}
}

// finish 是 15:05 的主动结束：处理等待中的消息，取出走完的 K 线，定最新行情，关闭流，之后写库。
func (s *Service) finish(now time.Time) {
	b := s.book
	s.drain(now)
	b.collect(now)
	b.closeQuotes()
	s.dropLink()
	b.release()
	s.stage, s.writing, s.written, s.retry, s.retryAt = stageFinish, true, false, 0, time.Time{}
}

// endAt 在账本日期之外（或时间不可信时）收尾：按账本最后一次处理的时刻报告中断并取出走完的 K 线。
func (s *Service) endAt() {
	b := s.book
	s.dropLink() // 已经在等待的旧流消息全部丢弃，不归入任何一天
	for _, sec := range b.securities {
		b.deactivate(sec, b.seen)
	}
	b.collect(b.seen)
	s.writing, s.retry, s.retryAt = true, 0, time.Time{}
}

// rollover 给前一天收尾。不调用 Resume，也不把新日期的时刻传给旧 Builder。
func (s *Service) rollover() {
	if s.stage == stageRun {
		s.endAt()
	}
	// 正在收尾或挂起时停止重试，直接写最后一次；最新行情保持已定的结果。
	s.stage, s.writing = stageRollover, true
	s.logger.Warn("intraday: 系统日期已经过了账本日期，给前一天收尾", "date", s.book.date)
}

// suspend 在系统日期早于账本日期时暂停：用账本最后处理的时刻收尾，不定稿。
func (s *Service) suspend() {
	if s.stage == stageRun {
		s.endAt()
	}
	s.stage, s.writing = stageSuspended, true
}

// resume 在系统时间回到账本日期后继续用原账本。
func (s *Service) resume() {
	s.stage, s.sess.nextDial = stageRun, time.Time{}
	s.writing, s.retry, s.retryAt, s.lastErr = false, 0, time.Time{}, nil
	delete(s.warned, "date")
	s.logger.Info("intraday: 系统时间已回到账本日期，继续接收", "date", s.book.date)
}

// applyList 处理名单变化。账本日期是今天时名单才跟着变，定稿之后也一样。
func (s *Service) applyList(now time.Time) {
	b := s.book
	if b == nil || b.date != dateOf(now) {
		return
	}
	was := b.indexKnown
	b.setList(s.list, now)
	if !was && b.indexKnown && (b.final || s.summary != nil) {
		// 缺口汇总当时只统计了自选，补上后再写一次。
		s.startSummary(s.summary != nil && s.summary.finalize)
	}
	if s.stage != stageRun {
		return
	}
	if len(b.want) == 0 { // 全部移出：不算错误，结束流等下一次变化
		s.dropLink()
		s.sess.nextDial = time.Time{}
		return
	}
	if s.link != nil && s.link.opened {
		s.pushList()
		if st := s.sess.status; st != nil {
			// 移出后又很快加入时，插件可能没有看到变化、不会再发状态，按最近一份状态恢复。
			s.applyStatus(*st, now)
		}
	}
}

// tick 是账本未定稿时每秒一次的检查。
func (s *Service) tick(now time.Time) {
	b := s.book
	if b == nil || b.final {
		return
	}
	switch s.stage {
	case stageRun:
		s.checkStream(now)
		s.warnIndex(b)
		b.collect(now)
		s.writing = len(b.w.pending) > 0 && !now.Before(s.retryAt)
		s.report(now)
	case stageFinish:
		switch {
		case len(b.w.pending) == 0:
		case s.written && !now.Before(timeOn(b.date, giveUpAt)):
			s.logger.Error("intraday: 到 15:10 仍写入失败，放弃", "date", b.date, "bars", len(b.w.pending))
			b.abandon(b.w.all())
		default:
			s.writing = !now.Before(s.retryAt)
		}
	}
}

// report 在 09:25 记一条订阅结果。
func (s *Service) report(now time.Time) {
	b, at := s.book, timeOn(s.book.date, reportAt)
	if s.sess.reported || now.Before(at) || !s.sess.createdAt.Before(at) {
		return
	}
	s.sess.reported = true
	active := b.activeCount()
	if active == 0 {
		s.logger.Warn("intraday: 09:25 仍没有任何代码生效", "date", b.date, "symbols", len(b.want), "error", s.lastErr)
		return
	}
	s.logger.Info("intraday: 订阅结果", "date", b.date, "active", active, "inactive", len(b.want)-active)
}

// hasWork 报告是否有下一步读写或流程推进要做。
func (s *Service) hasWork() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch b := s.book; {
	case b == nil:
		return false
	case s.summary != nil:
		return true
	case s.writing && len(b.w.pending) > 0:
		return true
	default:
		return (s.stage == stageFinish || s.stage == stageRollover) && len(b.w.pending) == 0
	}
}

// work 做一步：写一批、汇总读一只，或从写入转到汇总。读写在锁外。
func (s *Service) work() {
	s.step(func(time.Time) {}) // 两步读写之间同样先看时间
	s.mu.Lock()
	b := s.book
	switch {
	case b == nil:
		s.mu.Unlock()
	case s.summary != nil:
		s.mu.Unlock()
		s.summarize()
	case s.writing && len(b.w.pending) > 0:
		batch := b.nextBatch()
		b.markWritten(batch)
		s.mu.Unlock()
		if len(batch) > 0 {
			s.write(b, batch)
		}
	case (s.stage == stageFinish || s.stage == stageRollover) && len(b.w.pending) == 0:
		s.writing = false
		s.startSummary(true)
		s.mu.Unlock()
	default:
		s.mu.Unlock()
	}
}

// write 写一批并记录结果。
func (s *Service) write(b *book, batch []marketdata.Bar) {
	ctx, cancel := context.WithTimeout(s.runCtx, ioTimeout)
	defer cancel()
	err := s.bars.PutMinuteBars(ctx, barstore.StatusComputed, batch)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.written = true
	dropped, failed := b.done(batch, err)
	if dropped.IsValid() {
		s.logger.Error("intraday: 丢弃不合规的 1 分钟线", "date", b.date, "symbol", dropped, "error", err)
	}
	if !failed {
		if err == nil {
			if s.retry > 0 {
				s.logger.Info("intraday: 写入 1 分钟线已恢复", "date", b.date)
			}
			s.retry, s.retryAt = 0, time.Time{}
		}
		return
	}
	if s.runCtx.Err() != nil {
		return // 被 Close 取消：待写列表原样保留，由 flush 在停机时限内再写一次
	}
	s.lastErr = err
	switch s.stage {
	case stageRollover: // 每批只写一次
		b.abandon(batch)
		s.logger.Warn("intraday: 前一天的 1 分钟线写入失败，放弃", "date", b.date, "bars", len(batch), "error", err)
	case stageSuspended: // 失败的留在待写列表
		s.writing = false
		s.logger.Warn("intraday: 写入 1 分钟线失败，系统时间恢复后再写", "date", b.date, "error", err)
	default:
		if s.retry == 0 {
			s.logger.Warn("intraday: 写入 1 分钟线失败，稍后重试", "date", b.date, "bars", len(b.w.pending), "error", err)
		}
		s.retry = min(max(2*s.retry, time.Second), 30*time.Second)
		s.retryAt, s.writing = s.last.Add(s.retry), false
	}
}

// startSummary 开始一次缺口汇总。调用方持有 s.mu。
func (s *Service) startSummary(finalize bool) {
	b := s.book
	job := &summaryJob{date: b.date, symbols: slices.Clone(b.want), finalize: finalize, indexKnown: b.indexKnown}
	for _, sym := range job.symbols {
		if b.securities[sym].since.IsZero() {
			job.never++
		}
	}
	s.summary = job
}

// summarize 读一只证券的缺口；全部读完后记录汇总，需要时给账本定稿。
func (s *Service) summarize() {
	s.mu.Lock()
	job, b := s.summary, s.book
	if job.next >= len(job.symbols) {
		s.summary = nil
		if job.finalize {
			b.final, s.stage = true, stageDone
		}
		s.mu.Unlock()
		s.logSummary(job)
		if job.finalize {
			s.step(func(time.Time) {}) // 定稿后立即按当前时刻决定下一步：已收盘，或开始新的一天
		}
		return
	}
	sym := job.symbols[job.next]
	q := b.gapQuery(sym, b.securities[sym], timeOn(job.date, closeAt))
	s.mu.Unlock()
	job.next++

	ctx, cancel := context.WithTimeout(s.runCtx, ioTimeout)
	defer cancel()
	stored, err := s.bars.MinuteBars(ctx, q.stored())
	if err != nil {
		job.failed++
		s.rate("summary", "intraday: 读取已存的 1 分钟线失败", "symbol", sym, "error", err)
		return
	}
	if n := len(q.missing(stored)); n > 0 {
		job.securities++
		job.minutes += n
	}
}

func (s *Service) logSummary(job *summaryJob) {
	note := ""
	if !job.indexKnown {
		note = "成分股未知，只统计了自选"
	}
	if job.failed > 0 {
		s.logger.Warn("intraday: 缺口汇总无法统计", "date", job.date, "failed_symbols", job.failed, "note", note)
		return
	}
	level := slog.LevelInfo
	if job.minutes > 0 || note != "" {
		level = slog.LevelWarn
	}
	s.logger.Log(context.Background(), level, "intraday: 缺口汇总", "date", job.date, "symbols_with_gaps", job.securities,
		"minutes", job.minutes, "never_active", job.never, "note", note)
}

// arm 按需设置定时器：账本未定稿时每秒一次，否则最多一分钟后、或今天 09:00。
func (s *Service) arm() {
	s.mu.Lock()
	b, last := s.book, s.last
	s.mu.Unlock()
	want := last.Add(tickPeriod)
	if b == nil || b.final {
		want = last.Add(idlePeriod)
		if open := timeOn(dateOf(last), openAt); last.Before(open) && open.Before(want) {
			want = open
		}
	}
	if s.timer != nil {
		if !want.Before(s.timerAt) {
			return
		}
		s.timer.Stop()
	}
	s.timer, s.timerAt = s.clock.timer(want), want
}

// warnOnce 每天对同一件事只告警一次，detail 变化时立即再告警。调用方持有 s.mu。
func (s *Service) warnOnce(key, detail, msg string, args ...any) {
	mark := dateOf(s.last).String() + "\x00" + detail
	if s.warned[key] == mark {
		return
	}
	s.warned[key] = mark
	s.logger.Warn(msg, args...)
}

// rate 限频告警：每分钟最多一次，写明累计次数。只由主循环调用。
func (s *Service) rate(key, msg string, args ...any) {
	r := s.rates[key]
	if r == nil {
		r = &rateLimit{}
		s.rates[key] = r
	}
	r.count++
	if !r.at.IsZero() && s.last.Sub(r.at).Abs() < time.Minute {
		return
	}
	s.logger.Warn(msg, append(args, "count", r.count)...)
	r.at, r.count = s.last, 0
}

// shutdown 是 Close 触发的主动结束：不改最新行情的最终状态，写入不重试。
func (s *Service) shutdown() {
	s.step(func(now time.Time) {
		if b := s.book; b != nil && !b.final && s.stage == stageRun {
			s.drain(now)
			b.collect(now)
			b.release()
		}
		s.dropLink()
	})
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Lock()
	ctx := s.closeCtx
	s.mu.Unlock()
	s.closeErr = s.flush(ctx)
}

// flush 在停机时把未定稿账本的待写列表每批写一次。
func (s *Service) flush(ctx context.Context) error {
	var lost int
	var cause error
	for {
		s.mu.Lock()
		b := s.book
		if b == nil || b.final {
			s.mu.Unlock()
			break
		}
		batch := b.nextBatch()
		b.markWritten(batch)
		s.mu.Unlock()
		if len(batch) == 0 {
			break
		}
		wctx, cancel := context.WithTimeout(ctx, ioTimeout)
		err := s.bars.PutMinuteBars(wctx, barstore.StatusComputed, batch)
		cancel()
		s.mu.Lock()
		dropped, failed := b.done(batch, err)
		if failed {
			b.abandon(batch)
			lost, cause = lost+len(batch), err
		}
		s.mu.Unlock()
		if dropped.IsValid() {
			s.logger.Error("intraday: 丢弃不合规的 1 分钟线", "date", b.date, "symbol", dropped, "error", err)
		}
	}
	if lost > 0 {
		return fmt.Errorf("intraday: 停机写入 1 分钟线失败，剩余 %d 根: %w", lost, cause)
	}
	return nil
}

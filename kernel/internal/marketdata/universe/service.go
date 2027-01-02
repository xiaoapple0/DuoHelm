// Package universe 维护“要处理哪些证券”的两份名单：沪深 300 成分股与自选名单，并给出合并去重的结果。
//
// # 沪深 300 成分股
//
// 成分股经历史行情入口取得（history.Client.ListIndexConstituents），保存在行情库的 index_snapshot 与 index_constituent
// 两张表里，只经本包读写，只保存最近一份。整份通过校验（正好 300 只、不重复、都是沪深股票，来源日期合法、不晚于北京时间
// 今天、不早于本地已有的日期）才在一个写事务里整体替换；不通过或取数失败时保留旧名单。本地内容不合法时 IndexReady 为假、
// 记错误日志并从来源恢复（此时不比较日期）；读库本身失败时 [Open] 返回错误。
//
// [Service.Start] 启动一个刷新协程（不注册定时任务、不判断交易日）：启动后立即检查一次，之后每收到一次 Tick 检查一次；
// 没有可用名单、取得时间晚于当前时间，或最近一次成功早于最近的北京时间 08:00 时取一次。失败不分类，等下一次 Tick。
// 本包没有默认时钟、也不创建定时器：时间与节拍由 [Options.Now] 与 [Options.Tick] 注入。单次调用的时限由历史行情入口保证。
//
// # 自选名单
//
// 自选名单最多 [MaxWatchlist] 只，存在内核配置的 kernel/marketdata.watchlist 键里（升序、去重的 JSON 字符串数组，
// 空名单是 []），只经本包读写；键不存在是空名单，值不合法时 [Open] 返回错误。
//
// # 变化通知
//
// 服务只保存“当前快照 + 一个通道”。名单内容变化时换上新快照和新通道，再关闭旧通道；没有订阅者列表，也不经过事件总线。
// 使用方循环：调用 [Service.Current]，按快照处理，等通道关闭或自己的 ctx 结束，再调用 Current。快照和通道在同一把锁内
// 取得，所以不会漏掉变化；处理期间的多次变化合并成一次。
//
// # 锁的顺序
//
// 操作锁（opMu，只用于修改自选名单，持有期间读写配置库）→ 状态锁（mu，只保护内存中的快照、通道与启停标志，持有期间
// 不做任何 I/O）。只允许按这个顺序取锁。刷新协程写完行情库后只取状态锁。不在行情库的写事务里写配置，反过来也不行。
package universe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// Options 是 [Open] 的参数。
type Options struct {
	// Config 是保存自选名单的配置存储，必填（daemon 传 *config.Store）。
	Config ConfigStore
	// Market 是保存成分股的行情库，必填。
	Market *store.Market
	// Source 是成分股来源，必填（daemon 传 history.Client）。
	Source ConstituentSource
	// Logger 为 nil 时用 slog.Default()。
	Logger *slog.Logger
	// Now 取当前时间，必填。
	Now func() time.Time
	// Tick 每收到一个值，刷新协程检查一次是否要取成分股，必填。
	Tick <-chan time.Time
}

// Snapshot 是某一时刻的名单。所有名单按代码升序。
//
// IndexReady 为假时没有可用的成分股名单，Index 为空、All 只含自选名单。使用方必须把它当作“成分股未知”，
// 不能当作“没有成分股”。
type Snapshot struct {
	// IndexReady 表示是否有可用的沪深 300 成分股名单。
	IndexReady bool
	// Index 是沪深 300 成分股。
	Index []marketdata.Symbol
	// IndexDate 是来源给出的名单日期。
	IndexDate civil.Date
	// IndexFetchedAt 是最近一次成功取得成分股的时间。
	IndexFetchedAt time.Time
	// Watchlist 是自选名单。
	Watchlist []marketdata.Symbol
	// All 是两份名单合并去重的结果。
	All []marketdata.Symbol
}

// clone 返回不与 s 共享切片的副本。
func (s Snapshot) clone() Snapshot {
	s.Index = slices.Clone(s.Index)
	s.Watchlist = slices.Clone(s.Watchlist)
	s.All = slices.Clone(s.All)
	return s
}

// Service 是名单服务。零值不可用，用 [Open] 构造；方法可并发调用。
type Service struct {
	cfg    ConfigStore
	market *store.Market
	source ConstituentSource
	logger *slog.Logger
	clock  func() time.Time
	tick   <-chan time.Time

	closing context.Context // Close 时取消
	cancel  context.CancelFunc
	done    chan struct{} // 刷新协程退出时关闭

	opMu sync.Mutex // 操作锁：串行化“读配置 → 校验 → 写配置 → 更新内存”

	mu      sync.Mutex    // 状态锁：只保护下面四个字段
	snap    Snapshot      // 里面的切片在发布之后不再原地修改
	changed chan struct{} // 下一次名单变化时关闭
	started bool
	closed  bool
}

// Open 读出本地名单，不联网。自选名单的配置值不合法、读取配置或行情库失败时返回错误；本地成分股内容不合法
// 不是错误：记错误日志，IndexReady 为假，Start 之后从来源取得。
func Open(ctx context.Context, opts Options) (*Service, error) {
	switch {
	case opts.Config == nil || opts.Market == nil || opts.Source == nil:
		return nil, errors.New("universe: Config、Market 与 Source 不能为空")
	case opts.Now == nil || opts.Tick == nil:
		return nil, errors.New("universe: Now 与 Tick 不能为空")
	}
	s := &Service{
		cfg: opts.Config, market: opts.Market, source: opts.Source, logger: opts.Logger, clock: opts.Now, tick: opts.Tick,
		done: make(chan struct{}), changed: make(chan struct{}),
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	watchlist, err := loadWatchlist(ctx, opts.Config)
	if err != nil {
		return nil, err
	}
	s.snap.Watchlist = watchlist
	list, err := loadIndex(ctx, opts.Market.DB(), beijingDate(s.now()))
	switch {
	case errors.Is(err, errDamaged):
		s.logger.Error("universe: 本地成分股名单不合法，按成分股未知处理，将重新取得", "error", err)
	case err != nil:
		return nil, fmt.Errorf("universe: 读取本地成分股: %w", err)
	case list != nil:
		s.snap.IndexReady, s.snap.Index, s.snap.IndexDate, s.snap.IndexFetchedAt = true, list.symbols, list.date, list.fetchedAt
	}
	s.snap.All = merge(s.snap)
	s.closing, s.cancel = context.WithCancel(context.Background())
	return s, nil
}

// now 返回不带单调时钟读数的当前时间，包内取时间只经这里：带单调读数的时间只按单调时钟比较，系统时间被调回时看不出来。
func (s *Service) now() time.Time { return s.clock().Round(0) }

// Start 启动成分股刷新协程。重复调用或 Close 之后调用什么都不做。
func (s *Service) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.closed {
		return
	}
	s.started = true
	go s.run()
}

// Close 停止刷新并等刷新协程退出；返回 nil 之后本服务不再取数或写行情库。ctx 先结束时返回错误，之后可以再次调用。
// 可重复调用，没有 Start 过也可以调用。它不关闭 [Service.Current] 返回的通道，使用方靠自己的 ctx 退出。
func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true // 之后 Start 什么都不做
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
		return fmt.Errorf("universe: 等待刷新协程退出: %w", ctx.Err())
	}
}

// Current 返回当前快照的副本，以及一个在下一次名单变化时关闭的通道。只读内存。
func (s *Service) Current() (Snapshot, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap.clone(), s.changed
}

// publish 在状态锁内用 mutate 改出下一份快照；名单内容变了才关闭旧通道（只改日期与取得时间不算）。
// mutate 只能整个替换快照里的切片，不能原地修改。
func (s *Service) publish(mutate func(*Snapshot)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snap
	mutate(&next)
	next.All = merge(next)
	same := next.IndexReady == s.snap.IndexReady && slices.Equal(next.Index, s.snap.Index) && slices.Equal(next.Watchlist, s.snap.Watchlist)
	s.snap = next
	if !same {
		close(s.changed)
		s.changed = make(chan struct{})
	}
}

// merge 返回两份名单合并去重的新切片。
func merge(s Snapshot) []marketdata.Symbol {
	var all []marketdata.Symbol
	if s.IndexReady {
		all = append(all, s.Index...)
	}
	return normalize(append(all, s.Watchlist...))
}

// normalize 原地按代码升序排序并去重。
func normalize(list []marketdata.Symbol) []marketdata.Symbol {
	slices.SortFunc(list, func(a, b marketdata.Symbol) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(list)
}

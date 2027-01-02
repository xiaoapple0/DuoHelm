// Package universe 维护“要处理哪些证券”的两份名单：沪深 300 成分股与自选名单，并给出合并去重的结果。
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
// 操作锁（opMu，只用于修改自选名单，持有期间读写配置库）→ 状态锁（mu，只保护内存中的快照和通道，持有期间不做任何 I/O）。
// 只允许按这个顺序取锁。
package universe

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// Options 是 [Open] 的参数。
type Options struct {
	// Config 是保存自选名单的配置存储，必填（daemon 传 *config.Store）。
	Config ConfigStore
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
	cfg ConfigStore

	opMu sync.Mutex // 操作锁：串行化“读配置 → 校验 → 写配置 → 更新内存”

	mu      sync.Mutex    // 状态锁：只保护下面两个字段
	snap    Snapshot      // 里面的切片在发布之后不再原地修改
	changed chan struct{} // 下一次名单变化时关闭
}

// Open 读出本地名单，不联网。自选名单的配置值不合法或读取失败时返回错误。
func Open(ctx context.Context, opts Options) (*Service, error) {
	if opts.Config == nil {
		return nil, errors.New("universe: Config 不能为空")
	}
	watchlist, err := loadWatchlist(ctx, opts.Config)
	if err != nil {
		return nil, err
	}
	s := &Service{cfg: opts.Config, changed: make(chan struct{})}
	s.snap.Watchlist = watchlist
	s.snap.All = merge(s.snap)
	return s, nil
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

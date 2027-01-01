package supervisor

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// Manager 管理一组插件的 Supervisor，按插件 ID 索引。每个插件独立拉起、独立状态、独立失败：
// 一个插件的崩溃、卡死或清理失败不会影响其他插件。方法可并发调用。
type Manager struct {
	mu    sync.Mutex // 不与任何 Supervisor 的 mu 同时持有
	sups  map[string]*Supervisor
	added chan struct{} // 每次 Add 成功后关闭并替换，供 WaitConn 等待
}

// NewManager 创建空的 Manager。
func NewManager() *Manager {
	return &Manager{sups: make(map[string]*Supervisor), added: make(chan struct{})}
}

// Add 登记一个插件；id 为空或重复返回错误。
func (m *Manager) Add(id string, s *Supervisor) error {
	if id == "" || s == nil {
		return errors.New("supervisor: 插件 ID 与 Supervisor 都不能为空")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.sups[id]; dup {
		return fmt.Errorf("supervisor: 插件 %q 已登记", id)
	}
	m.sups[id] = s
	close(m.added)
	m.added = make(chan struct{})
	return nil
}

// Get 返回登记的 Supervisor。
func (m *Manager) Get(id string) (*Supervisor, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sups[id]
	return s, ok
}

// snapshot 返回按 ID 排序的登记项副本；调用方在锁外对它们逐个操作。
func (m *Manager) snapshot() (ids []string, sups []*Supervisor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked()
}

// listLocked 是 snapshot 的实现；调用方持有 mu。
func (m *Manager) listLocked() (ids []string, sups []*Supervisor) {
	for id := range m.sups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		sups = append(sups, m.sups[id])
	}
	return ids, sups
}

// Statuses 返回全部插件当前状态的快照。
func (m *Manager) Statuses() map[string]Status {
	ids, sups := m.snapshot()
	out := make(map[string]Status, len(ids))
	for i, id := range ids {
		out[id] = sups[i].Status()
	}
	return out
}

// StartAll 逐个启用全部插件。某个插件启动失败（failed / incompatible）不影响其余插件；
// 返回的错误汇总了所有失败的插件（已在运行的不算失败）。
func (m *Manager) StartAll() error {
	ids, sups := m.snapshot()
	var errs []error
	for i, s := range sups {
		if err := s.Start(); err != nil && !errors.Is(err, ErrAlreadyRunning) {
			errs = append(errs, fmt.Errorf("插件 %q: %w", ids[i], err))
		}
	}
	return errors.Join(errs...)
}

// StopAll 并发停用全部插件并等待全部完成：总耗时取决于最慢的那个，而不是各插件之和。
// 返回的错误汇总了所有停用失败（进程树清理失败）的插件。
func (m *Manager) StopAll() error {
	ids, sups := m.snapshot()
	errs := make([]error, len(sups))
	var wg sync.WaitGroup
	for i, s := range sups {
		wg.Go(func() {
			if err := s.Stop(); err != nil {
				errs[i] = fmt.Errorf("插件 %q: %w", ids[i], err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Conn 立即返回提供 contract 的唯一已启用插件的业务连接，或明确的错误，不阻塞。
//
// “已启用”指状态是 starting（含退避）或 active，且本次启动所用清单声明了该契约；握手时多报的契约不算。
// 错误可用 errors.Is 判断：[ErrNoProvider]、[ErrPluginUnavailable]、[ErrAmbiguousProvider]（文本按登记名排序列出；
// 即使其中只有一个 active 也算冲突，避免一个插件短暂重启时调用方被悄悄切到另一个）与 [ErrContractNotCallable]。
// 已经取得的连接不会因为后来启用了另一个同契约插件而失效。
func (m *Manager) Conn(contract string) (*PluginConn, error) {
	conn, _, err := m.lookup(contract)
	return conn, err
}

// WaitConn 等到有可用的业务连接，或 ctx 结束。[ErrAmbiguousProvider] 与 [ErrContractNotCallable] 立即返回，
// 其他原因继续等。因 ctx 结束返回时，错误同时满足 errors.Is(err, ctx.Err()) 与最后一次的不可用原因。
//
// 它等待状态变化，不得在 [Options.OnStateChange] 回调里调用（[Manager.Conn] 可以）。
func (m *Manager) WaitConn(ctx context.Context, contract string) (*PluginConn, error) {
	for {
		conn, changed, err := m.lookup(contract)
		if ctxErr := ctx.Err(); ctxErr != nil {
			if err != nil {
				return nil, fmt.Errorf("supervisor: 等待契约 %q: %w: %w", contract, ctxErr, err)
			}
			return nil, fmt.Errorf("supervisor: 等待契约 %q: %w", contract, ctxErr)
		}
		if err == nil || errors.Is(err, ErrAmbiguousProvider) || errors.Is(err, ErrContractNotCallable) {
			return conn, err
		}
		cases := []reflect.SelectCase{{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())}}
		for _, ch := range changed {
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)})
		}
		reflect.Select(cases)
	}
}

// lookup 按契约查找连接，并返回此后可能改变结果的事件对应的通道（新增插件、各插件的状态或连接变化）。
// 每个通道都与它对应的数据在同一次持锁时读出，不会漏掉通知。
func (m *Manager) lookup(contract string) (*PluginConn, []<-chan struct{}, error) {
	if contract == "" || contract == manifest.LifecycleContract {
		return nil, nil, fmt.Errorf("%w: %q", ErrContractNotCallable, contract)
	}
	m.mu.Lock()
	ids, sups := m.listLocked()
	changed := []<-chan struct{}{m.added}
	m.mu.Unlock()

	var (
		names    []string // 提供该契约的插件登记名（ids 已排序，所以它也有序）
		pluginID string
		live     *liveConn
	)
	for i, s := range sups {
		st, declares, conn, ch := s.provider(contract)
		changed = append(changed, ch)
		if declares && (st.State == StateStarting || st.State == StateActive) {
			names = append(names, ids[i])
			pluginID, live = st.PluginID, conn
		}
	}
	switch {
	case len(names) == 0:
		return nil, changed, fmt.Errorf("%w: %q", ErrNoProvider, contract)
	case len(names) > 1:
		return nil, changed, fmt.Errorf("%w: 契约 %q 由 %s 同时声明", ErrAmbiguousProvider, contract, strings.Join(names, ", "))
	case live == nil:
		return nil, changed, fmt.Errorf("%w: 插件 %q", ErrPluginUnavailable, names[0])
	}
	return &PluginConn{pluginID: pluginID, contract: contract, live: live}, changed, nil
}

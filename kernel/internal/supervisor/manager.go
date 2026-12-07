package supervisor

import (
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Manager 管理一组插件的 Supervisor，按插件 ID 索引。每个插件独立拉起、独立状态、独立失败：
// 一个插件的崩溃、卡死或清理失败不会影响其他插件。方法可并发调用。
type Manager struct {
	mu   sync.Mutex
	sups map[string]*Supervisor
}

// NewManager 创建空的 Manager。
func NewManager() *Manager { return &Manager{sups: make(map[string]*Supervisor)} }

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

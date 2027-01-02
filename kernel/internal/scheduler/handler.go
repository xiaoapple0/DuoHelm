package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// RunInfo 描述一次被触发的运行，传给 handler。后续可能追加字段；handler 应按字段名使用。
type RunInfo struct {
	TaskID string
	RunID  string
	// ScheduledFor 是本次触发本应发生的时刻（不是实际开始时刻）。
	ScheduledFor time.Time
}

// HandlerFunc 是进程内注册的任务回调。目前唯一的生产 handler 是历史行情更新（marketdata/histupdate/runner）；
// 调度器不调用插件。
type HandlerFunc func(ctx context.Context, run RunInfo) error

// ErrHandlerExists 表示该名字已注册过回调；注册不会覆盖已有回调。
var ErrHandlerExists = errors.New("scheduler: handler 已注册")

// Registry 是进程内的 handler 注册表，零值可用，并发安全。它是实例而不是包级全局：测试之间不共享已注册的名字。
type Registry struct {
	mu sync.RWMutex
	m  map[string]HandlerFunc
}

// NewRegistry 返回一个空的注册表。
func NewRegistry() *Registry { return &Registry{} }

// RegisterHandler 注册名为 name 的回调。name 的格式与 Task.Handler 相同（manifest.ValidateIdentifier），
// fn 不得为 nil，重复注册返回 [ErrHandlerExists]（不覆盖）。
// 注册与任务持久化互相独立：Upsert / Ensure 不检查 Handler 是否已注册，未注册的 Handler 由运行引擎在触发时按 fail-closed
// 处理：记 skipped / handler_not_registered，不运行。
func (r *Registry) RegisterHandler(name string, fn HandlerFunc) error {
	if err := manifest.ValidateIdentifier(name); err != nil {
		return fmt.Errorf("scheduler: handler 名: %w", err)
	}
	if fn == nil {
		return fmt.Errorf("scheduler: handler %q 的回调不能为空", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.m[name]; ok {
		return fmt.Errorf("%w: %q", ErrHandlerExists, name)
	}
	if r.m == nil {
		r.m = map[string]HandlerFunc{}
	}
	r.m[name] = fn
	return nil
}

// Handler 返回已注册的回调；没有注册返回 false。
func (r *Registry) Handler(name string) (HandlerFunc, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	fn, ok := r.m[name]
	return fn, ok
}

// Names 返回全部已注册的名字（升序）。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.m))
	for n := range r.m {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

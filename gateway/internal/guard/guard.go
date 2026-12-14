package guard

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

// Window 是频次限额的滑动窗口长度。
const Window = time.Minute

// 调低限额时的可判别错误（映射到 SetGuard 的 InvalidArgument 由 gRPC 层负责；其余错误视为持久化失败）。
var (
	// ErrWiden 表示请求会放宽限额：上限大于当前值，或白名单含当前白名单之外的方法。
	ErrWiden = errors.New("guard: 限额只允许调低，不允许放宽")
	// ErrInvalid 表示请求的数值或白名单条目不合法（上限为 0、条目重复等）。
	ErrInvalid = errors.New("guard: 限额参数不合法")
)

// ConfigStore 是 guard 依赖的配置持久化接口，*state.Store 满足它。
type ConfigStore interface {
	// Config 返回当前配置的内存快照。
	Config() state.Config
	// SaveConfig 校验并原子写盘，成功后才更新快照。
	SaveConfig(state.Config) error
}

// Counters 是 guard 自启动以来按原因分类的拒绝次数（与 gateway.proto 的 RejectionCounters 中属于 guard 的三项一致）。
type Counters struct {
	ExecutionDisabled uint64
	NotAllowed        uint64
	RateLimited       uint64
}

// Guard 是兜底限额与本地禁止执行开关。方法并发安全。
type Guard struct {
	store ConfigStore
	clock gwcrypto.Clock

	// writeMu 串行化“读当前配置 → 修改 → 落盘”，避免两个并发修改互相覆盖。
	writeMu sync.Mutex

	// rateMu 保护 calls；裁决热路径只持有它与 store 的读快照，不会被落盘阻塞。
	rateMu sync.Mutex
	calls  []time.Time // 窗口内已放行调用的时刻，按放行顺序

	executionDisabled, notAllowed, rateLimited atomic.Uint64
}

// New 创建 Guard。clock 为 nil 时使用系统时间。
func New(store ConfigStore, clock gwcrypto.Clock) (*Guard, error) {
	if store == nil {
		return nil, errors.New("guard: store 不能为空")
	}
	if clock == nil {
		clock = gwcrypto.SystemClock
	}
	return &Guard{store: store, clock: clock}, nil
}

func errExecutionDisabled() error {
	return status.Error(codes.FailedPrecondition, "gateway: 本地已禁止执行")
}

func errNotAllowed() error {
	return status.Error(codes.PermissionDenied, "gateway: 方法不在允许清单")
}

func errRateLimited() error {
	return status.Error(codes.PermissionDenied, "gateway: 超过每分钟调用上限")
}

// Check 在转发前裁决一次调用，fullMethod 是 gRPC 的 FullMethod（如 `/duohelm.echo.v1.EchoService/Echo`）。
// 放行返回 nil 并占用一次频次额度；拒绝返回带 gRPC 状态码的错误，且不占用额度。
func (g *Guard) Check(fullMethod string) error {
	cfg := g.store.Config() // 一次快照：开关、白名单与上限来自同一时刻
	if cfg.ExecutionDisabled {
		g.executionDisabled.Add(1)
		return errExecutionDisabled()
	}
	method, ok := strings.CutPrefix(fullMethod, "/")
	if !ok || !slices.Contains(cfg.AllowedMethods, method) {
		g.notAllowed.Add(1)
		return errNotAllowed()
	}
	if !g.admit(cfg.MaxCallsPerMinute) {
		g.rateLimited.Add(1)
		return errRateLimited()
	}
	return nil
}

// admit 在滑动窗口内尝试占用一次额度。上限为 0（配置损坏）一律拒绝。
func (g *Guard) admit(limit uint32) bool {
	g.rateMu.Lock()
	defer g.rateMu.Unlock()
	now := g.clock.Now()
	// 丢弃已滑出窗口的记录。age < 0（时钟回拨）的记录保留：偏向拒绝，直到时钟追上。
	drop := 0
	for drop < len(g.calls) && now.Sub(g.calls[drop]) >= Window {
		drop++
	}
	g.calls = g.calls[drop:]
	if uint64(len(g.calls)) >= uint64(limit) {
		return false
	}
	g.calls = append(g.calls, now)
	return true
}

// ExecutionDisabled 返回本地“禁止执行”开关的当前值。
func (g *Guard) ExecutionDisabled() bool { return g.store.Config().ExecutionDisabled }

// Config 返回当前生效的配置快照。
func (g *Guard) Config() state.Config { return g.store.Config() }

// Rejections 返回 guard 的拒绝计数快照。
func (g *Guard) Rejections() Counters {
	return Counters{
		ExecutionDisabled: g.executionDisabled.Load(),
		NotAllowed:        g.notAllowed.Load(),
		RateLimited:       g.rateLimited.Load(),
	}
}

// SetExecutionDisabled 打开或关闭本地“禁止执行”开关并持久化。幂等：值不变时不写盘。
// 落盘失败返回错误且开关保持原值（打开失败时网关并未禁止执行，调用方必须据此报告失败）。
func (g *Guard) SetExecutionDisabled(disabled bool) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	cfg := g.store.Config()
	if cfg.ExecutionDisabled == disabled {
		return nil
	}
	cfg.ExecutionDisabled = disabled
	if err := g.store.SaveConfig(cfg); err != nil {
		return fmt.Errorf("guard: 持久化禁止执行开关: %w", err)
	}
	return nil
}

// Lowering 描述一次只调低的修改；nil 字段保持不变。
type Lowering struct {
	// MaxCallsPerMinute 是新的每分钟上限，必须大于 0 且不超过当前值。
	MaxCallsPerMinute *uint32
	// AllowedMethods 是新的白名单，必须是当前白名单的子集且不重复；指向空切片表示清空白名单。
	AllowedMethods *[]string
}

// Lower 在不放宽限额的前提下调整配置，成功持久化后返回生效的完整配置。幂等：结果与当前相同时不写盘。
// 放宽返回 [ErrWiden]，不合法返回 [ErrInvalid]（均可用 errors.Is 判别），其余错误是持久化失败，配置保持不变。
// 本地“禁止执行”开关不受影响。
func (g *Guard) Lower(l Lowering) (state.Config, error) {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	cur := g.store.Config()
	next := cur
	if l.MaxCallsPerMinute != nil {
		switch max := *l.MaxCallsPerMinute; {
		case max == 0:
			return state.Config{}, fmt.Errorf("%w: max_calls_per_minute 必须大于 0", ErrInvalid)
		case max > cur.MaxCallsPerMinute:
			return state.Config{}, fmt.Errorf("%w: max_calls_per_minute %d 大于当前值 %d", ErrWiden, max, cur.MaxCallsPerMinute)
		}
		next.MaxCallsPerMinute = *l.MaxCallsPerMinute
	}
	if l.AllowedMethods != nil {
		methods := slices.Clone(*l.AllowedMethods)
		for i, m := range methods {
			if slices.Contains(methods[:i], m) {
				return state.Config{}, fmt.Errorf("%w: allowed_methods[%d] 重复", ErrInvalid, i)
			}
			if !slices.Contains(cur.AllowedMethods, m) {
				return state.Config{}, fmt.Errorf("%w: allowed_methods[%d] 不在当前白名单内", ErrWiden, i)
			}
		}
		if methods == nil {
			methods = []string{}
		}
		next.AllowedMethods = methods
	}
	if next.MaxCallsPerMinute == cur.MaxCallsPerMinute && slices.Equal(next.AllowedMethods, cur.AllowedMethods) {
		return cur, nil
	}
	if err := g.store.SaveConfig(next); err != nil {
		return state.Config{}, fmt.Errorf("guard: 持久化兜底限额: %w", err)
	}
	return g.store.Config(), nil
}

package halt

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// TopicHalt 是急停或解除成功后发布的事件 Topic，Payload 是按值的 [State]。事件在写事务提交之后发布，不保证送达
	// （总线缓冲区满时丢弃，见 eventbus 包注释）：需要可靠的状态请读 [Controller.State]。
	TopicHalt = "kernel.halt"

	// ActionHalt 与 ActionResume 是审计 action。
	ActionHalt   = "kernel.halt"
	ActionResume = "kernel.resume"

	// ReasonHalted 是 [Controller.Allow] 拒绝时给出的原因（scheduler 记为 "gate_denied: halted"）。
	ReasonHalted = "halted"

	// MaxReasonBytes 与 MaxClientBytes 是 reason 与 client 的字节数上限。
	MaxReasonBytes = 256
	MaxClientBytes = 64
)

// ErrInvalid 表示参数不合规（client 或 reason）；没有发生任何读写。
var ErrInvalid = errors.New("halt: 参数不合规")

// ErrCorruptState 表示 halt_state 里的行不合法：状态未知，拒绝当作“未急停”（Fail-Closed）。
var ErrCorruptState = errors.New("halt: halt_state 的行不合法")

// State 是急停状态快照。零值表示从未急停。SinceNs、Reason 与 ByClient 描述最近一次状态变化（急停或解除）。
type State struct {
	Halted   bool
	SinceNs  int64  // 最近一次状态变化的 UTC 纳秒时间戳；从未变化时为 0
	Reason   string // 最近一次变化的原因，可为空
	ByClient string // 最近一次变化的发起方客户端类型（cli / tui / kernel ...）；从未变化时为空
}

// Controller 是全局急停控制器，用 [Open] 构造，可被多个 goroutine 并发使用。
type Controller struct {
	st    *store.Store
	log   *audit.Log
	bus   *eventbus.Bus
	clock Clock

	mu    sync.Mutex // 串行化 Halt / Resume（含写事务与发布）
	state atomic.Pointer[State]
}

var _ scheduler.Gate = (*Controller)(nil)

// Open 读出持久化的急停状态并缓存在内存。bus 可为 nil（不发布事件）；clock 为 nil 时使用 [SystemClock]；st 与 log 不能为空。
// 表中没有行视为未急停；行不合法返回满足 errors.Is(err, [ErrCorruptState]) 的错误（Fail-Closed），读取失败同样是错误。
// 表由 store 的迁移 0040_halt.sql 创建。
func Open(ctx context.Context, st *store.Store, log *audit.Log, bus *eventbus.Bus, clock Clock) (*Controller, error) {
	if st == nil || log == nil {
		return nil, errors.New("halt: Open 的 store 与 audit.Log 不能为空")
	}
	if clock == nil {
		clock = SystemClock
	}
	s, err := load(ctx, st)
	if err != nil {
		return nil, err
	}
	c := &Controller{st: st, log: log, bus: bus, clock: clock}
	c.state.Store(&s)
	return c, nil
}

// load 读取并校验 halt_state。列类型在 SQLite 里是弱类型，所以按动态类型严格检查，而不是依赖 Scan 的宽松转换。
func load(ctx context.Context, st *store.Store) (State, error) {
	rows, err := st.DB().QueryContext(ctx, `SELECT id, halted, since_ns, reason, by_client FROM halt_state`)
	if err != nil {
		return State{}, fmt.Errorf("halt: 读取 halt_state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out State
	n := 0
	for rows.Next() {
		var id, halted, since, reason, client any
		if err := rows.Scan(&id, &halted, &since, &reason, &client); err != nil {
			return State{}, fmt.Errorf("halt: 读取 halt_state: %w", err)
		}
		n++
		s, err := decodeRow(id, halted, since, reason, client)
		if err != nil {
			return State{}, err
		}
		out = s
	}
	if err := rows.Err(); err != nil {
		return State{}, fmt.Errorf("halt: 读取 halt_state: %w", err)
	}
	if n > 1 {
		return State{}, fmt.Errorf("%w: 有 %d 行，至多允许 1 行", ErrCorruptState, n)
	}
	return out, nil
}

func decodeRow(id, halted, since, reason, client any) (State, error) {
	i, ok1 := id.(int64)
	h, ok2 := halted.(int64)
	ns, ok3 := since.(int64)
	r, ok4 := reason.(string)
	c, ok5 := client.(string)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return State{}, fmt.Errorf("%w: 列类型不符", ErrCorruptState)
	}
	if i != 1 {
		return State{}, fmt.Errorf("%w: id = %d，只允许 1", ErrCorruptState, i)
	}
	if h != 0 && h != 1 {
		return State{}, fmt.Errorf("%w: halted = %d，只允许 0 或 1", ErrCorruptState, h)
	}
	s := State{Halted: h == 1, SinceNs: ns, Reason: r, ByClient: c}
	if err := validateState(s); err != nil {
		return State{}, fmt.Errorf("%w: %w", ErrCorruptState, err)
	}
	return s, nil
}

// validateState 是读（[Open]）与写（[Controller.Halt] / [Controller.Resume]）共用的状态校验：写进去的状态下次一定能 Open。
func validateState(s State) error {
	if s.SinceNs <= 0 {
		return fmt.Errorf("since_ns = %d，必须为正", s.SinceNs)
	}
	if err := validateClient(s.ByClient); err != nil {
		return err
	}
	return validateReason(s.Reason)
}

func validateClient(c string) error {
	if c == "" {
		return fmt.Errorf("%w: client 不能为空", ErrInvalid)
	}
	return validateText("client", c, MaxClientBytes)
}

func validateReason(r string) error { return validateText("reason", r, MaxReasonBytes) }

func validateText(name, s string, max int) error {
	if len(s) > max {
		return fmt.Errorf("%w: %s %d 字节，超过上限 %d", ErrInvalid, name, len(s), max)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: %s 不是合法 UTF-8", ErrInvalid, name)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: %s 含控制字符", ErrInvalid, name)
		}
	}
	return nil
}

// State 返回当前急停状态的内存快照：不做 I/O，并发安全。
func (c *Controller) State() State { return *c.state.Load() }

// Allow 实现 scheduler.Gate：未急停时放行，急停时返回 (false, [ReasonHalted])。只读内存快照，不做 I/O。
func (c *Controller) Allow(context.Context, scheduler.Task) (bool, string) {
	if c.state.Load().Halted {
		return false, ReasonHalted
	}
	return true, ""
}

// Halt 进入急停并返回新状态。actor 是审计的操作者（客户端发起的操作为 "user"），client 是客户端类型（必填，≤ [MaxClientBytes]
// 字节），reason 可为空（≤ [MaxReasonBytes] 字节）；二者不合规返回满足 errors.Is(err, [ErrInvalid]) 的错误，没有发生任何读写。
// 已处于急停时直接返回当前状态，不写库、不写审计、不发事件（此时也不校验 actor）。否则在同一个写事务里更新 halt_state
// 并写 kernel.halt 审计，提交成功后更新内存并发布 [TopicHalt]；事务失败（含审计写入失败）时内存状态不变并返回错误。
func (c *Controller) Halt(ctx context.Context, actor, client, reason string) (State, error) {
	return c.transition(ctx, true, actor, client, reason)
}

// Resume 解除急停并返回新状态，语义与 [Controller.Halt] 对称：未处于急停时幂等返回当前状态；否则写 kernel.resume 审计。
func (c *Controller) Resume(ctx context.Context, actor, client, reason string) (State, error) {
	return c.transition(ctx, false, actor, client, reason)
}

func (c *Controller) transition(ctx context.Context, halted bool, actor, client, reason string) (State, error) {
	if err := validateClient(client); err != nil {
		return State{}, err
	}
	if err := validateReason(reason); err != nil {
		return State{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur := c.State(); cur.Halted == halted {
		return cur, nil
	}
	now := c.clock.Now()
	ns := now.UnixNano()
	if !now.Equal(time.Unix(0, ns)) {
		return State{}, errors.New("halt: 时钟时间超出纳秒时间戳可表示的范围")
	}
	next := State{Halted: halted, SinceNs: ns, Reason: reason, ByClient: client}
	if err := validateState(next); err != nil {
		return State{}, fmt.Errorf("halt: 新状态不合法: %w", err)
	}
	action := ActionResume
	if halted {
		action = ActionHalt
	}
	hv := 0
	if halted {
		hv = 1
	}
	if err := c.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, ?, ?, ?, ?)
			 ON CONFLICT (id) DO UPDATE SET halted = excluded.halted, since_ns = excluded.since_ns,
			   reason = excluded.reason, by_client = excluded.by_client`,
			hv, next.SinceNs, next.Reason, next.ByClient); err != nil {
			return fmt.Errorf("halt: 写入 halt_state: %w", err)
		}
		if _, err := c.log.AppendTx(ctx, tx, audit.Entry{
			Actor: actor, Action: action, Payload: map[string]any{"client": client, "reason": reason},
		}); err != nil {
			return fmt.Errorf("halt: 写审计: %w", err)
		}
		return nil
	}); err != nil {
		return State{}, err
	}
	c.state.Store(&next)
	if c.bus != nil {
		c.bus.Publish(eventbus.Event{Topic: TopicHalt, Payload: next})
	}
	return next, nil
}

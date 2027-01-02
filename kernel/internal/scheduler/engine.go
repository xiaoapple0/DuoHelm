package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime/debug"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// DefaultHandlerTimeout 是 handler 的默认超时（[Options.DefaultTimeout] 为 0 时使用）。
const DefaultHandlerTimeout = 5 * time.Minute

var (
	// ErrAlreadyStarted 表示引擎已被 Start 过：Engine 只能 Start 一次。
	ErrAlreadyStarted = errors.New("scheduler: 引擎已启动过，Engine 只能 Start 一次")
	// ErrEngineStopped 表示引擎已 Stop（含 Start 过程中被 Stop）：Engine 不能在 Stop 之后重新启动。
	ErrEngineStopped = errors.New("scheduler: 引擎已停止")
	// ErrNotRunning 表示 Reload 时引擎尚未 Start 或已 Stop。
	ErrNotRunning = errors.New("scheduler: 引擎未在运行")
)

// Gate 是放行检查：到点的任务在调用 handler 之前必须被它放行。默认实现 [AllowAll] 永远放行；全局急停由
// kernel/internal/halt 的 Controller 实现（M3.1，daemon 自 M3.3 起装配它），测试用假实现模拟“全局暂停”。
// Allow 返回 false 时本次触发记为 skipped（reason 为 "gate_denied"，reason 非空时形如 "gate_denied: <reason>"），
// 不调用 handler。Allow 必须不阻塞太久且并发安全；它 panic 按拒绝处理（fail-closed）。
type Gate interface {
	Allow(ctx context.Context, task Task) (allowed bool, reason string)
}

type allowAllGate struct{}

func (allowAllGate) Allow(context.Context, Task) (bool, string) { return true, "" }

// AllowAll 是永远放行的 [Gate]，[Options.Gate] 为空时的默认值。
var AllowAll Gate = allowAllGate{}

// Options 是 [NewEngine] 的参数。
type Options struct {
	// Store、Registry、Calendar 必填。
	Store    *Store
	Registry *Registry
	Calendar Calendar
	// Bus 为空时不发布事件。
	Bus *eventbus.Bus
	// Clock 为空时使用 [SystemClock]。
	Clock Clock
	// Gate 为空时使用 [AllowAll]。
	Gate Gate
	// DefaultTimeout 是 handler 的默认超时；0 表示 [DefaultHandlerTimeout]，负数非法。
	DefaultTimeout time.Duration
	// TaskTimeout 可为空；非空时对每次运行先问它，返回值大于 0 则覆盖 DefaultTimeout（“任务级可配置”的实现方式：
	// 任务规格 JSON 已固化为 v1，不为超时新增字段）。
	TaskTimeout func(Task) time.Duration
	// Logger 为空时使用 slog.Default()。无法落盘、无法继续的错误只经它报告。
	Logger *slog.Logger
}

type engineState int

const (
	stateNew engineState = iota
	stateRunning
	stateStopped
)

// plan 是一个启用任务的下一次计划触发。
type plan struct {
	task Task
	next Occurrence
}

// Engine 是由可注入时钟驱动的调度运行引擎。用 [NewEngine] 构造，[Engine.Start] 启动，[Engine.Stop] 停止；
// 只能启动一次，方法并发安全。
type Engine struct {
	store       *Store
	reg         *Registry
	cal         Calendar
	bus         *eventbus.Bus
	clock       Clock
	gate        Gate
	defTimeout  time.Duration
	taskTimeout func(Task) time.Duration
	log         *slog.Logger

	stopCh chan struct{} // Stop 时关闭
	wake   chan struct{} // Reload 唤醒循环（容量 1）

	// reloadMu 让 Reload 之间整体串行（读任务、重算、替换计划），否则先读到旧任务列表的一方可能后写，
	// 覆盖掉新任务。加锁顺序固定为 reloadMu → mu；持有 mu 时不读库、也不取 reloadMu。
	reloadMu sync.Mutex
	// reloadListed 只供测试：在 Reload 读完任务之后、取 mu 之前调用。
	reloadListed func()

	mu        sync.Mutex
	state     engineState
	plans     map[string]plan
	inflight  map[string]struct{} // 正在运行的任务（同任务防重叠的唯一真相源，不读 DB）
	wg        sync.WaitGroup      // 运行中的 handler 及其监督协程
	loopDone  chan struct{}       // 触发循环退出；循环未启动时为 nil
	runCtx    context.Context     // 所有 handler 的父 ctx；Stop 超过期限时才被取消
	runCancel context.CancelCauseFunc
}

// NewEngine 校验参数并构造引擎（不启动）。
func NewEngine(o Options) (*Engine, error) {
	switch {
	case o.Store == nil:
		return nil, errors.New("scheduler: Options.Store 不能为空")
	case o.Registry == nil:
		return nil, errors.New("scheduler: Options.Registry 不能为空")
	case o.Calendar == nil:
		return nil, errors.New("scheduler: Options.Calendar 不能为空")
	case o.DefaultTimeout < 0:
		return nil, fmt.Errorf("scheduler: Options.DefaultTimeout 不能为负数: %s", o.DefaultTimeout)
	}
	e := &Engine{
		store: o.Store, reg: o.Registry, cal: o.Calendar, bus: o.Bus,
		clock: o.Clock, gate: o.Gate, defTimeout: o.DefaultTimeout, taskTimeout: o.TaskTimeout, log: o.Logger,
		stopCh:   make(chan struct{}),
		wake:     make(chan struct{}, 1),
		plans:    map[string]plan{},
		inflight: map[string]struct{}{},
	}
	if e.clock == nil {
		e.clock = SystemClock
	}
	if e.gate == nil {
		e.gate = AllowAll
	}
	if e.defTimeout == 0 {
		e.defTimeout = DefaultHandlerTimeout
	}
	if e.log == nil {
		e.log = slog.Default()
	}
	return e, nil
}

// Start 完成重启恢复并启动触发循环。ctx 只管启动阶段（读写存储、恢复）：Start 返回后，引擎的生命周期由 [Engine.Stop] 决定，
// 与 ctx 无关。步骤：
//  1. 把上个进程遗留的 running 记录改为 failed / kernel_restarted；
//  2. 读取全部任务（任一行损坏即整体失败，Start 返回错误且引擎不再可用——读取失败是“未知”，不是“没有任务”）；
//  3. 对每个启用的任务，对最近一次本应触发却没有运行记录的时刻按 Misfire 策略补跑或记 missed（见 doc.go）；
//  4. 为每个启用的任务计算下一次触发并启动循环。
//
// 只能调用一次；Stop 之后调用返回 [ErrEngineStopped]。
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	switch e.state {
	case stateRunning:
		e.mu.Unlock()
		return ErrAlreadyStarted
	case stateStopped:
		e.mu.Unlock()
		return ErrEngineStopped
	}
	e.state = stateRunning
	e.runCtx, e.runCancel = context.WithCancelCause(context.Background())
	e.mu.Unlock()

	if err := e.recoverAndPlan(ctx); err != nil {
		e.abortStart(err)
		return err
	}

	e.mu.Lock()
	if e.state != stateRunning { // Start 期间被 Stop
		e.mu.Unlock()
		return ErrEngineStopped
	}
	e.loopDone = make(chan struct{})
	go e.loop(e.loopDone)
	e.mu.Unlock()
	return nil
}

// abortStart 在 Start 失败时让引擎进入 stopped（此时还没有任何协程被启动，除了可能的补跑 handler，它们会被取消并由 wg 跟踪）。
func (e *Engine) abortStart(cause error) {
	e.mu.Lock()
	if e.state == stateRunning {
		e.state = stateStopped
		close(e.stopCh)
	}
	e.mu.Unlock()
	e.runCancel(cause)
}

// Stop 取消等待中的定时器，不再触发任何任务，并等待运行中的 handler 返回；ctx 到期时取消这些 handler 的 ctx
// 并返回包装了 ctx.Err() 的错误（仍在运行的记录会在下次启动时被改为 failed / kernel_restarted）。
// 在 Start 返回之后调用时，Stop 返回 nil 之后不会再有任何触发、写入或事件发布（与 Start 并发调用时，Start 内的恢复阶段
// 可能在 Stop 返回之后仍写入记录并发布事件，调用方应先等 Start 返回）。幂等；未 Start 就 Stop 使引擎直接进入 stopped。
func (e *Engine) Stop(ctx context.Context) error {
	e.mu.Lock()
	switch e.state {
	case stateNew:
		e.state = stateStopped
		close(e.stopCh)
		e.mu.Unlock()
		return nil
	case stateRunning:
		e.state = stateStopped
		close(e.stopCh)
	}
	loopDone := e.loopDone
	e.mu.Unlock()

	done := make(chan struct{})
	go func() {
		if loopDone != nil {
			<-loopDone
		}
		e.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		if e.runCancel != nil {
			e.runCancel(ErrEngineStopped)
		}
		return nil
	case <-ctx.Done():
		if e.runCancel != nil {
			e.runCancel(fmt.Errorf("%w: Stop 的等待期限已到", ErrEngineStopped))
		}
		return fmt.Errorf("scheduler: Stop 在等待运行中的 handler 时被中止: %w", ctx.Err())
	}
}

// Reload 重新读取全部任务并按当前日历重新计划触发：Store 的 Upsert / Ensure / Delete 不通知引擎，日历内容变化也不通知，
// 之后调用 Reload 才会生效。任一行损坏时返回错误且保持原计划不变。
//
// 规格没变的任务同样重算（日历可能变了）：原计划的时刻还没到就从现在往后算；已经到点但还没处理的，
// 从该时刻前 1 纳秒算起——日历仍判定为交易日时这次触发不会丢。已经写入的运行记录不受影响。
func (e *Engine) Reload(ctx context.Context) error {
	e.reloadMu.Lock()
	defer e.reloadMu.Unlock()
	e.mu.Lock()
	running := e.state == stateRunning
	e.mu.Unlock()
	if !running {
		return ErrNotRunning
	}
	rows, err := e.store.listRows(ctx)
	if err != nil {
		return err
	}
	if e.reloadListed != nil {
		e.reloadListed()
	}
	e.mu.Lock()
	if e.state != stateRunning {
		e.mu.Unlock()
		return ErrNotRunning
	}
	// 在锁内读时间：锁外读到的旧时间可能早于刚被处理掉的触发，把它重新排一次。
	now := e.clock.Now()
	next := make(map[string]plan, len(rows))
	for _, r := range rows {
		if !r.task.Enabled {
			continue
		}
		after := now
		if old, ok := e.plans[r.task.ID]; ok && !old.next.At.After(now) && reflect.DeepEqual(old.task, r.task) {
			after = old.next.At.Add(-time.Nanosecond)
		}
		if p, ok := e.planFrom(r.task, after); ok {
			next[r.task.ID] = p
		}
	}
	e.plans = next
	e.mu.Unlock()
	select {
	case e.wake <- struct{}{}:
	default:
	}
	return nil
}

// planFrom 计算 task 严格晚于 after 的下一次触发。没有（Once 已过）或无法计算（扫描上限、日历 nil 等）返回 false；
// 后者记日志：该任务在下一次 Reload 之前不会再被计划，而不是立即重算空转。
func (e *Engine) planFrom(task Task, after time.Time) (plan, bool) {
	occ, err := Next(e.cal, task, after)
	if err != nil {
		if !errors.Is(err, ErrNoOccurrence) {
			e.log.Error("scheduler: 无法计算任务的下一次触发，该任务暂不再被调度（Reload 后重试）", "task_id", task.ID, "error", err)
		}
		return plan{}, false
	}
	return plan{task: task, next: occ}, true
}

// loop 是触发循环：等待最早的计划触发（经注入时钟的定时器），到点后依次处理全部到点的触发。
// 没有任何计划时只等 Reload 或 Stop，不轮询、不空转。
func (e *Engine) loop(done chan struct{}) {
	defer close(done)
	for {
		e.mu.Lock()
		at, ok := e.earliestLocked()
		e.mu.Unlock()
		var timer Timer
		var tc <-chan time.Time
		if ok {
			timer = e.clock.NewTimer(at)
			tc = timer.C()
		}
		select {
		case <-e.stopCh:
			if timer != nil {
				timer.Stop()
			}
			return
		case <-e.wake:
			if timer != nil {
				timer.Stop()
			}
		case <-tc:
			e.fire()
		}
	}
}

func (e *Engine) earliestLocked() (time.Time, bool) {
	var at time.Time
	found := false
	for _, p := range e.plans {
		if !found || p.next.At.Before(at) {
			at, found = p.next.At, true
		}
	}
	return at, found
}

// popDue 取出一个触发时刻不晚于 now 的计划（时刻相同按任务 ID），并把该任务的计划推进到下一次。
// 引擎已停止返回 false。
func (e *Engine) popDue(now time.Time) (Task, Occurrence, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state != stateRunning {
		return Task{}, Occurrence{}, false
	}
	var best plan
	found := false
	for _, p := range e.plans {
		if p.next.At.After(now) {
			continue
		}
		if !found || p.next.At.Before(best.next.At) || (p.next.At.Equal(best.next.At) && p.task.ID < best.task.ID) {
			best, found = p, true
		}
	}
	if !found {
		return Task{}, Occurrence{}, false
	}
	if np, ok := e.planFrom(best.task, best.next.At); ok {
		e.plans[best.task.ID] = np
	} else {
		delete(e.plans, best.task.ID)
	}
	return best.task, best.next, true
}

// fire 处理全部已到点的触发。每次都重新读取任务：启用状态与 Handler 以触发那一刻的库里的值为准。
// 计划带着日历错误时到点再查一次日历（见 [Engine.recheckCalendar]）。
// 长时间跳变（例如机器休眠后恢复）会让多个触发时刻同时到点，按时刻顺序逐个处理，不丢也不合并。
func (e *Engine) fire() {
	for {
		task, occ, ok := e.popDue(e.clock.Now())
		if !ok {
			return
		}
		fresh, err := e.store.Get(e.runCtx, task.ID)
		switch {
		case errors.Is(err, ErrNotFound):
			e.dropPlan(task.ID)
			continue
		case err != nil:
			// 读取失败是“未知”：无法判断该不该跑，也就不能记录它——只报告，绝不在不确定时调用 handler。
			e.log.Error("scheduler: 触发时无法读取任务，本次触发被放弃", "task_id", task.ID, "scheduled_for", occ.At, "error", err)
			continue
		}
		if fresh.Enabled && occ.CalendarErr != nil {
			var trading bool
			if occ, trading = e.recheckCalendar(task, occ); !trading {
				continue
			}
		}
		e.dispatch(e.runCtx, fresh, occ)
	}
}

// recheckCalendar 对排计划时日历出错的触发再查一次日历：排计划之后日历可能已经取到，而 Reload 还没执行或失败了。
// planned 必须是计划里的任务：触发时刻是按它的触发器算的，刚读出的任务可能已改过触发器而还没 Reload。
//
// 返回 false 表示日历明确回答该日不是交易日，这次触发到此结束（不留记录）。返回 true 时交给检查链：
// 是交易日则清除 CalendarErr；仍然出错则换成这次的错误（照旧 fail-closed 记 skipped）；计划里的触发器不是
// TradingDayAt 则原样返回。调用时不持有引擎的锁。
func (e *Engine) recheckCalendar(planned Task, occ Occurrence) (Occurrence, bool) {
	tr, ok := planned.Trigger.(TradingDayAt)
	if !ok {
		return occ, true
	}
	// occ.At 恒为上海时区，它的日期就是要查的自然日。
	trading, err := e.cal.IsTradingDay(tr.Exchange, civil.DateOf(occ.At))
	if err != nil {
		occ.CalendarErr = err
		return occ, true
	}
	occ.CalendarErr = nil
	return occ, trading
}

func (e *Engine) dropPlan(id string) {
	e.mu.Lock()
	delete(e.plans, id)
	e.mu.Unlock()
}

// dispatch 对一次触发依次检查：启用状态 → 日历 → 放行检查 → handler 已注册 → 同任务是否仍在运行，
// 任一不满足记 skipped 及原因，全部通过才开始运行。触发时刻 (task_id, scheduled_for_ns) 已有记录则什么也不做。
func (e *Engine) dispatch(ctx context.Context, task Task, occ Occurrence) {
	switch {
	case !task.Enabled:
		e.recordTerminal(ctx, task, occ, RunSkipped, ReasonTaskDisabled)
		return
	case occ.CalendarErr != nil:
		e.log.Warn("scheduler: 日历不可用，本次触发记为 skipped（fail-closed）", "task_id", task.ID, "scheduled_for", occ.At, "error", occ.CalendarErr)
		e.recordTerminal(ctx, task, occ, RunSkipped, ReasonCalendarUnavailable)
		return
	}
	if allowed, why := e.allow(ctx, task); !allowed {
		reason := ReasonGateDenied
		if why != "" {
			reason += ": " + why
		}
		e.recordTerminal(ctx, task, occ, RunSkipped, reason)
		return
	}
	fn, ok := e.reg.Handler(task.Handler)
	if !ok {
		e.recordTerminal(ctx, task, occ, RunSkipped, ReasonHandlerNotRegistered)
		return
	}
	switch e.claim(task.ID) {
	case claimStopped:
		return
	case claimBusy:
		e.recordTerminal(ctx, task, occ, RunSkipped, ReasonPreviousStillRunning)
		return
	}
	e.startRun(ctx, task, fn, occ)
}

func (e *Engine) allow(ctx context.Context, task Task) (allowed bool, reason string) {
	defer func() {
		if r := recover(); r != nil {
			e.log.Error("scheduler: Gate.Allow panic，按拒绝处理", "task_id", task.ID, "panic", r)
			allowed, reason = false, "gate_panic"
		}
	}()
	return e.gate.Allow(ctx, task)
}

type claimResult int

const (
	claimOK claimResult = iota
	claimBusy
	claimStopped
)

// claim 在持锁时检查引擎仍在运行、该任务没有上一轮在跑，并登记一次运行（含 wg 计数）。
// “已停止”的判断与登记在同一把锁内，所以 Stop 返回后不会再有新的运行。
func (e *Engine) claim(id string) claimResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state != stateRunning {
		return claimStopped
	}
	if _, busy := e.inflight[id]; busy {
		return claimBusy
	}
	e.inflight[id] = struct{}{}
	e.wg.Add(2) // handler 协程与监督协程
	return claimOK
}

// unclaim 清除登记：运行真正结束（handler 已返回）后，或 running 记录没能写入时。
func (e *Engine) unclaim(id string) {
	e.mu.Lock()
	delete(e.inflight, id)
	e.mu.Unlock()
}

// recordTerminal 写入一条 skipped / missed 记录（从未开始、立即结束）并发布对应事件。
// 该触发时刻已有记录（ErrRunExists）时静默返回 false。
func (e *Engine) recordTerminal(ctx context.Context, task Task, occ Occurrence, status RunStatus, reason string) bool {
	runID, err := newRunID()
	if err != nil {
		e.log.Error("scheduler: 无法生成 run_id", "task_id", task.ID, "error", err)
		return false
	}
	fin := e.clock.Now().UnixNano()
	reason = truncateReason(reason)
	err = e.store.InsertRun(ctx, Run{
		RunID: runID, TaskID: task.ID, ScheduledForNs: occ.At.UnixNano(),
		FinishedAtNs: &fin, Status: status, Reason: reason,
	})
	if err != nil {
		if !errors.Is(err, ErrRunExists) {
			e.log.Error("scheduler: 无法写入运行记录", "task_id", task.ID, "status", status, "scheduled_for", occ.At, "error", err)
		}
		return false
	}
	topic := TopicRunSkipped
	if status == RunMissed {
		topic = TopicRunMissed
	}
	e.publish(topic, task.ID, runID, status, reason, occ.At)
	return true
}

func (e *Engine) publish(topic, taskID, runID string, status RunStatus, reason string, scheduledFor time.Time) {
	if e.bus == nil {
		return
	}
	e.bus.Publish(eventbus.Event{Topic: topic, Payload: RunEvent{
		TaskID: taskID, RunID: runID, Status: status, Reason: reason, ScheduledFor: scheduledFor,
	}})
}

func (e *Engine) timeoutFor(task Task) time.Duration {
	if e.taskTimeout != nil {
		if d := e.taskTimeout(task); d > 0 {
			return d
		}
	}
	return e.defTimeout
}

// startRun 写入 running 记录（它同时是“同一次触发只跑一次”的占位，写入失败或已有记录都不调用 handler），
// 创建超时定时器，发布 started 事件，再在独立协程里运行 handler——触发循环从不等待 handler。
// 调用方已 claim 成功；失败时在此 unclaim。
func (e *Engine) startRun(ctx context.Context, task Task, fn HandlerFunc, occ Occurrence) {
	undo := func() {
		e.unclaim(task.ID)
		e.wg.Done()
		e.wg.Done()
	}
	runID, err := newRunID()
	if err != nil {
		e.log.Error("scheduler: 无法生成 run_id", "task_id", task.ID, "error", err)
		undo()
		return
	}
	start := e.clock.Now()
	startedNs := start.UnixNano()
	err = e.store.InsertRun(ctx, Run{
		RunID: runID, TaskID: task.ID, ScheduledForNs: occ.At.UnixNano(),
		StartedAtNs: &startedNs, Status: RunRunning,
	})
	if err != nil {
		if !errors.Is(err, ErrRunExists) {
			e.log.Error("scheduler: 无法写入 running 记录，不调用 handler", "task_id", task.ID, "scheduled_for", occ.At, "error", err)
		}
		undo()
		return
	}
	timeout := e.timeoutFor(task)
	timer := e.clock.NewTimer(start.Add(timeout))
	hctx, cancel := context.WithCancelCause(e.runCtx)
	e.publish(TopicRunStarted, task.ID, runID, RunRunning, "", occ.At)

	info := RunInfo{TaskID: task.ID, RunID: runID, ScheduledFor: occ.At}
	done := make(chan error, 1)
	go func() {
		defer e.wg.Done()
		done <- e.callHandler(hctx, fn, info)
	}()
	go func() {
		defer e.wg.Done()
		defer cancel(nil)
		defer timer.Stop()
		select {
		case err := <-done:
			// 先落盘、再清除登记、最后发事件：收到 finished 事件时，同任务的新触发已经可以运行。
			status, reason, ok := e.persistFinish(task.ID, runID, err)
			e.unclaim(task.ID)
			if ok {
				e.publish(TopicRunFinished, task.ID, runID, status, reason, occ.At)
			}
		case <-timer.C():
			errTimeout := fmt.Errorf("%s: 超过 %s", ReasonHandlerTimeout, timeout)
			cancel(errTimeout)
			// 超时就记 failed；但 handler 可能不理会 ctx、仍在运行，所以登记保留到它真正返回，
			// 在此之前同任务的新触发仍记 previous_still_running，不会与它重叠。
			if status, reason, ok := e.persistFinish(task.ID, runID, errTimeout); ok {
				e.publish(TopicRunFinished, task.ID, runID, status, reason, occ.At)
			}
			if err := <-done; err != nil { // 结果已按超时记录；这里只是等 handler 返回
				e.log.Debug("scheduler: 超时的 handler 已返回", "task_id", task.ID, "run_id", runID, "error", err)
			}
			e.unclaim(task.ID)
		}
	}()
}

// panicError 表示 handler panic。
type panicError struct{ value any }

func (p panicError) Error() string { return fmt.Sprintf("%s: %v", ReasonHandlerPanic, p.value) }

// callHandler 调用 fn，把 panic 转为错误（不影响调度器与其他任务）。
func (e *Engine) callHandler(ctx context.Context, fn HandlerFunc, info RunInfo) (err error) {
	defer func() {
		if r := recover(); r != nil {
			e.log.Error("scheduler: handler panic", "task_id", info.TaskID, "run_id", info.RunID, "panic", r, "stack", string(debug.Stack()))
			err = panicError{value: r}
		}
	}()
	return fn(ctx, info)
}

// persistFinish 把 running 记录流转为 succeeded / failed。写入失败时记录保持 running（下次启动会改为
// failed / kernel_restarted），返回 ok=false，调用方不发布事件。写入用不随 Stop 取消的 ctx：结果必须落盘。
func (e *Engine) persistFinish(taskID, runID string, herr error) (status RunStatus, reason string, ok bool) {
	status = RunSucceeded
	if herr != nil {
		status, reason = RunFailed, truncateReason(herr.Error())
	}
	err := e.store.FinishRun(context.WithoutCancel(e.runCtx), runID, status, reason, e.clock.Now().UnixNano())
	if err != nil {
		e.log.Error("scheduler: 无法写入运行结果，记录将保持 running 直到下次启动", "task_id", taskID, "run_id", runID, "error", err)
		return status, reason, false
	}
	return status, reason, true
}

// newRunID 返回 128 位随机数的小写十六进制（32 字符）。
func newRunID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/config"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/gatewayclient"
	"github.com/xiaoapple0/duohelm/kernel/internal/halt"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// 本文件是控制 API（kernel/internal/api）的适配器：api 包不导入任何其他 kernel/internal 包，
// 它需要的各个小接口由 daemon 在这里用 supervisor、scheduler、audit、config、halt、eventbus 实现（M3.3）。

const (
	// disabledKey 是 config 的 kernel 命名空间里保存“用户停用的插件”的键，值是排好序、去重的 JSON 字符串数组。
	disabledKey = "plugins.disabled"
	// userActor 是客户端发起的写操作在审计里的 actor，与 api.ActorUser 同值。
	userActor = api.ActorUser
)

// parseDisabled 解析 plugins.disabled 的值：只接受 JSON 字符串数组（元素非空）。null、对象、含非字符串或空字符串的数组、
// 数组之后的多余内容都是非法值：读取到非法值意味着“用户想停用哪些插件”未知，不能当作空列表（Fail-Closed）。
func parseDisabled(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("不是 JSON 数组")
	}
	var names []string
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&names); err != nil {
		return nil, errors.New("不是 JSON 字符串数组")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("数组之后有多余内容")
	}
	if slices.Contains(names, "") {
		return nil, errors.New("含空字符串")
	}
	return names, nil
}

// disabledList 是停用列表的内存副本加持久化：LoadDisabled / SaveDisabled 以 config 里的值为准（api 在 pluginMu 里串行化读改写），
// 内存副本只给“必须是内存读取”的 ListPlugins 与 Plugin 用，它在 SaveDisabled 成功之后才更新。
type disabledList struct {
	cfg *config.Store

	mu  sync.RWMutex
	set map[string]bool
}

// loadDisabled 读取 config 里的停用列表。键不存在是空列表；值不合法或读取失败返回错误，错误里指明配置键。
func loadDisabled(ctx context.Context, cfg *config.Store) ([]string, error) {
	raw, err := cfg.Get(ctx, config.KernelNamespace, disabledKey)
	if errors.Is(err, config.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取配置 %s/%s: %w", config.KernelNamespace, disabledKey, err)
	}
	names, err := parseDisabled(raw)
	if err != nil {
		return nil, fmt.Errorf("配置 %s/%s 的值不是合法的 JSON 字符串数组（%v），拒绝启动：请修正或删除该配置项", config.KernelNamespace, disabledKey, err)
	}
	return names, nil
}

func newDisabledList(cfg *config.Store, names []string) *disabledList {
	d := &disabledList{cfg: cfg}
	d.replace(names)
	return d
}

func (d *disabledList) replace(names []string) {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	d.mu.Lock()
	d.set = set
	d.mu.Unlock()
}

func (d *disabledList) has(name string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.set[name]
}

// LoadDisabled 实现 [api.DisabledStore]。
func (d *disabledList) LoadDisabled(ctx context.Context) ([]string, error) {
	return loadDisabled(ctx, d.cfg)
}

// SaveDisabled 实现 [api.DisabledStore]：写 config（同事务产生一条 config.change 审计，actor 为 user），成功后更新内存副本。
func (d *disabledList) SaveDisabled(ctx context.Context, names []string) error {
	if names == nil {
		names = []string{} // nil 切片会被编码成 null，下次启动会被当作非法值
	}
	raw, err := json.Marshal(names)
	if err != nil {
		return fmt.Errorf("编码停用列表: %w", err)
	}
	if err := d.cfg.Set(ctx, userActor, config.KernelNamespace, disabledKey, raw); err != nil {
		return err
	}
	d.replace(names)
	return nil
}

// pluginAdapter 把 supervisor.Manager 接成 [api.PluginReader] 与 [api.PluginController]。
type pluginAdapter struct {
	mgr      *supervisor.Manager
	disabled *disabledList
}

func toPluginInfo(name string, st supervisor.Status, disabled bool) api.PluginInfo {
	return api.PluginInfo{
		Name: name, PluginID: st.PluginID, State: api.PluginState(st.State), Reason: st.Reason, AutoPaused: st.AutoPaused,
		ConsecutiveFailures: clampInt32(st.ConsecutiveFailures), Launches: clampInt32(st.Launches), InBackoff: st.InBackoff,
		Disabled: disabled,
	}
}

func clampInt32(n int) int32 { return int32(min(max(n, 0), 1<<31-1)) }

// PluginCounts 实现 [api.PluginReader]。不认识的状态不计入任何一类（客户端在 ListPlugins 里按未知看到它）。
func (a *pluginAdapter) PluginCounts() api.PluginCounts {
	var c api.PluginCounts
	for _, st := range a.mgr.Statuses() {
		switch st.State {
		case supervisor.StateOff:
			c.Off++
		case supervisor.StateStarting:
			c.Starting++
		case supervisor.StateActive:
			c.Active++
		case supervisor.StatePaused:
			c.Paused++
		case supervisor.StateFailed:
			c.Failed++
		case supervisor.StateIncompatible:
			c.Incompatible++
		}
	}
	return c
}

// ListPlugins 实现 [api.PluginReader]。
func (a *pluginAdapter) ListPlugins() []api.PluginInfo {
	statuses := a.mgr.Statuses()
	out := make([]api.PluginInfo, 0, len(statuses))
	for name, st := range statuses {
		out = append(out, toPluginInfo(name, st, a.disabled.has(name)))
	}
	return out
}

// Plugin 实现 [api.PluginController]。
func (a *pluginAdapter) Plugin(name string) (api.PluginInfo, error) {
	s, ok := a.mgr.Get(name)
	if !ok {
		return api.PluginInfo{}, api.ErrNotFound
	}
	return toPluginInfo(name, s.Status(), a.disabled.has(name)), nil
}

func (a *pluginAdapter) get(name string) (*supervisor.Supervisor, error) {
	s, ok := a.mgr.Get(name)
	if !ok {
		return nil, api.ErrNotFound
	}
	return s, nil
}

// Start 实现 [api.PluginController]：把 supervisor 的可预期错误映射为 api 的哨兵（原错误保留在链上，供日志与错误文本使用）。
func (a *pluginAdapter) Start(_ context.Context, name string) error {
	s, err := a.get(name)
	if err != nil {
		return err
	}
	switch err := s.Start(); {
	case err == nil:
		return nil
	case errors.Is(err, supervisor.ErrAlreadyRunning):
		return fmt.Errorf("%w: %w", api.ErrAlreadyRunning, err)
	case errors.Is(err, supervisor.ErrNotStarted):
		return fmt.Errorf("%w: %w", api.ErrNotStarted, err)
	default:
		return err
	}
}

// Stop 实现 [api.PluginController]。
func (a *pluginAdapter) Stop(_ context.Context, name string) error {
	s, err := a.get(name)
	if err != nil {
		return err
	}
	return s.Stop()
}

// Pause 实现 [api.PluginController]。
func (a *pluginAdapter) Pause(_ context.Context, name string) error {
	s, err := a.get(name)
	if err != nil {
		return err
	}
	if err := s.Pause(); errors.Is(err, supervisor.ErrNotRunning) {
		return fmt.Errorf("%w: %w", api.ErrNotRunning, err)
	} else if err != nil {
		return err
	}
	return nil
}

// taskAdapter 把 scheduler.Store 接成 [api.TaskReader]。
type taskAdapter struct {
	store *scheduler.Store
	cal   scheduler.Calendar
	now   func() time.Time
}

// TaskCount 实现 [api.TaskReader]。
func (a *taskAdapter) TaskCount(ctx context.Context) (int, error) {
	tasks, err := a.store.List(ctx)
	if err != nil {
		return 0, err
	}
	return len(tasks), nil
}

// triggerSummary 生成触发规则的人类可读摘要；秒为 0 时省略秒。
func triggerSummary(t scheduler.Task) string {
	switch tr := t.Trigger.(type) {
	case scheduler.TradingDayAt:
		at := fmt.Sprintf("%02d:%02d", tr.At.Hour, tr.At.Minute)
		if tr.At.Second != 0 {
			at = tr.At.String()
		}
		return fmt.Sprintf("%s 交易日 %s (%s)", tr.Exchange, at, scheduler.ExchangeTimeZone)
	case scheduler.Once:
		loc, err := scheduler.Location()
		if err != nil {
			return "一次性 " + tr.At.UTC().Format("2006-01-02 15:04") + " UTC"
		}
		return "一次性 " + tr.At.In(loc).Format("2006-01-02 15:04")
	}
	return "未知触发规则"
}

// nextRunNs 返回任务的下一次触发时刻；任务未启用、Next 失败或日历不可用（At 不可信）时返回 nil，不让整个请求失败。
func (a *taskAdapter) nextRunNs(t scheduler.Task) *int64 {
	if !t.Enabled {
		return nil
	}
	occ, err := scheduler.Next(a.cal, t, a.now())
	if err != nil || occ.CalendarErr != nil {
		return nil
	}
	ns := occ.At.UnixNano()
	return &ns
}

// ListTasks 实现 [api.TaskReader]。
func (a *taskAdapter) ListTasks(ctx context.Context) ([]api.TaskInfo, error) {
	tasks, err := a.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]api.TaskInfo, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, api.TaskInfo{
			ID: t.ID, Handler: t.Handler, Enabled: t.Enabled, TriggerSummary: triggerSummary(t), NextRunNs: a.nextRunNs(t),
		})
	}
	return out, nil
}

// ListTaskRuns 实现 [api.TaskReader]：先确认任务存在，再倒序读取运行记录；scheduler 的 ErrNotFound / ErrInvalid 映射为 api 的哨兵。
func (a *taskAdapter) ListTaskRuns(ctx context.Context, taskID string, limit int) ([]api.TaskRun, error) {
	if _, err := a.store.Get(ctx, taskID); err != nil {
		return nil, mapSchedulerErr(err)
	}
	runs, err := a.store.ListRunsDesc(ctx, taskID, limit)
	if err != nil {
		return nil, mapSchedulerErr(err)
	}
	out := make([]api.TaskRun, 0, len(runs))
	for _, r := range runs {
		out = append(out, api.TaskRun{
			RunID: r.RunID, ScheduledForNs: r.ScheduledForNs, StartedAtNs: r.StartedAtNs, FinishedAtNs: r.FinishedAtNs,
			Status: string(r.Status), Reason: r.Reason,
		})
	}
	return out, nil
}

func mapSchedulerErr(err error) error {
	switch {
	case errors.Is(err, scheduler.ErrNotFound):
		return fmt.Errorf("%w: %w", api.ErrNotFound, err)
	case errors.Is(err, scheduler.ErrInvalid):
		return fmt.Errorf("%w: %w", api.ErrInvalidArgument, err)
	}
	return err
}

// auditAdapter 把 audit.Log 接成 [api.AuditReader] 与 [api.AuditWriter]。
type auditAdapter struct{ log *audit.Log }

// ListAudit 实现 [api.AuditReader]。
func (a *auditAdapter) ListAudit(ctx context.Context, afterSeq int64, limit int, descending bool) ([]api.AuditRecord, error) {
	recs, err := a.log.List(ctx, afterSeq, limit, descending)
	if err != nil {
		return nil, err
	}
	out := make([]api.AuditRecord, 0, len(recs))
	for _, r := range recs {
		out = append(out, api.AuditRecord{Seq: r.Seq, TsNs: r.TsNs, Actor: r.Actor, Action: r.Action, Payload: r.Payload, Hash: r.Hash})
	}
	return out, nil
}

// VerifyAudit 实现 [api.AuditReader]：链校验不通过是正常结果（Valid=false），只有读库等 I/O 失败才返回错误。
func (a *auditAdapter) VerifyAudit(ctx context.Context) (api.AuditVerification, error) {
	res, err := a.log.Verify(ctx)
	if err != nil {
		var ve *audit.VerifyError
		if errors.Is(err, audit.ErrChainInvalid) && errors.As(err, &ve) {
			return api.AuditVerification{Valid: false, FailedSeq: ve.Seq, Reason: string(ve.Reason)}, nil
		}
		return api.AuditVerification{}, err
	}
	return api.AuditVerification{Valid: true, RecordCount: res.Records, TailSeq: res.HeadSeq, TailHash: res.HeadHash}, nil
}

// Record 实现 [api.AuditWriter]。
func (a *auditAdapter) Record(ctx context.Context, actor, action string, payload map[string]any) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: actor, Action: action, Payload: payload})
	return err
}

// haltAdapter 把 halt.Controller 接成 [api.HaltReader] 与 [api.HaltController]。
type haltAdapter struct{ ctl *halt.Controller }

func toHaltState(s halt.State) api.HaltState {
	return api.HaltState{Halted: s.Halted, SinceNs: s.SinceNs, Reason: s.Reason, ByClient: s.ByClient}
}

// HaltState 实现 [api.HaltReader]。
func (a *haltAdapter) HaltState() api.HaltState { return toHaltState(a.ctl.State()) }

// Halt 实现 [api.HaltController]。
func (a *haltAdapter) Halt(ctx context.Context, actor, client, reason string) (api.HaltState, error) {
	s, err := a.ctl.Halt(withHaltAuditExtra(ctx), actor, client, reason)
	return toHaltState(s), mapHaltErr(err)
}

// Resume 实现 [api.HaltController]。
func (a *haltAdapter) Resume(ctx context.Context, actor, client, reason string) (api.HaltState, error) {
	s, err := a.ctl.Resume(withHaltAuditExtra(ctx), actor, client, reason)
	return toHaltState(s), mapHaltErr(err)
}

// withHaltAuditExtra 把 api 层注入的审计元数据（api.WithAuditMeta，如远程网页管理的 device_id）转交给 halt 控制器，
// 让 kernel.halt / kernel.resume 审计带上同样的字段。halt 不能导入 api（R17），所以由本适配器在二者之间转换。
func withHaltAuditExtra(ctx context.Context) context.Context {
	return halt.WithAuditExtra(ctx, api.AuditMetaFrom(ctx))
}

func mapHaltErr(err error) error {
	if errors.Is(err, halt.ErrInvalid) {
		return fmt.Errorf("%w: %w", api.ErrInvalidArgument, err)
	}
	return err
}

// eventAdapter 把事件总线接成 [api.EventSource]：每条流只订阅一次空前缀（缓冲 [api.EventBufferSize]），
// 前缀过滤在 api 的流循环里完成，客户端传来的字符串不会到达对非法前缀 panic 的总线。
type eventAdapter struct{ bus *eventbus.Bus }

// SubscribeEvents 实现 [api.EventSource]。
func (a *eventAdapter) SubscribeEvents() api.EventSubscription {
	sub := a.bus.Subscribe("", api.EventBufferSize)
	s := &eventSub{
		sub: sub, out: make(chan api.SourceEvent, api.EventBufferSize),
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	go s.pump()
	return s
}

// eventSub 把总线订阅里的事件转成 [api.SourceEvent]。Close 取消总线订阅、结束转换协程并等它退出。
type eventSub struct {
	sub  *eventbus.Subscription
	out  chan api.SourceEvent
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

func (s *eventSub) pump() {
	defer close(s.done)
	defer close(s.out)
	for ev := range s.sub.C() {
		select {
		case s.out <- toSourceEvent(ev):
		case <-s.stop:
			return
		}
	}
}

// C 实现 [api.EventSubscription]。
func (s *eventSub) C() <-chan api.SourceEvent { return s.out }

// Dropped 实现 [api.EventSubscription]：总线订阅缓冲区满而丢弃的累计数。
func (s *eventSub) Dropped() uint64 { return s.sub.Dropped() }

// Close 实现 [api.EventSubscription]，可重复调用。
func (s *eventSub) Close() {
	s.once.Do(func() {
		s.sub.Close()
		close(s.stop)
	})
	<-s.done
}

// toSourceEvent 把总线事件的 Payload 转成 api 的值类型；不认识的 Payload 原样放进去，由 api 丢弃并记日志。
func toSourceEvent(ev eventbus.Event) api.SourceEvent {
	out := api.SourceEvent{Topic: ev.Topic, TsNs: ev.TsNs, Payload: ev.Payload}
	switch p := ev.Payload.(type) {
	case PluginStateEvent:
		out.Payload = api.PluginStateEvent{
			Name: p.PluginDir, PluginID: p.PluginID, From: api.PluginState(p.From), To: api.PluginState(p.To), Reason: p.Reason,
		}
	case scheduler.RunEvent:
		out.Payload = api.TaskRunEvent{
			TaskID: p.TaskID, RunID: p.RunID, Status: string(p.Status), Reason: p.Reason, ScheduledForNs: p.ScheduledFor.UnixNano(),
		}
	case halt.State:
		out.Payload = toHaltState(p)
	case gatewayclient.StateEvent:
		out.Payload = api.GatewayStateEvent{GatewayID: p.GatewayID, From: api.GatewayState(p.Previous), To: api.GatewayState(p.State), Reason: p.Reason}
	}
	return out
}

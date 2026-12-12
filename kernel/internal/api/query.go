package api

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

const (
	// DefaultTaskRunsLimit 是 ListTaskRuns 的 limit 为 0 时的默认条数；MaxTaskRunsLimit 是上限，超过视为越界（不截断）。
	DefaultTaskRunsLimit = 50
	MaxTaskRunsLimit     = 500
	// DefaultAuditLimit 是 ListAudit 的 limit 为 0 时的默认条数；MaxAuditLimit 是上限，超过视为越界（不截断）。
	DefaultAuditLimit = 100
	MaxAuditLimit     = 1000
)

var (
	// ErrNotFound 由数据来源（适配器）返回（可用 %w 包装），服务端映射为 CodeNotFound。
	ErrNotFound = errors.New("api: 目标不存在")
	// ErrInvalidArgument 由数据来源（适配器）返回（可用 %w 包装），服务端映射为 CodeInvalidArgument。
	ErrInvalidArgument = errors.New("api: 参数不合法")
)

// PluginState 是插件的统一状态，取值与插件托管的六种状态同名。
type PluginState string

// 六种已知的插件状态。
const (
	PluginOff          PluginState = "off"
	PluginStarting     PluginState = "starting"
	PluginActive       PluginState = "active"
	PluginPaused       PluginState = "paused"
	PluginFailed       PluginState = "failed"
	PluginIncompatible PluginState = "incompatible"
)

// pluginStateToProto 把状态映射到契约枚举；不认识的取值返回 PLUGIN_STATE_UNSPECIFIED 与 false（客户端按“未知”处理，不当作任何一种已知状态）。
func pluginStateToProto(s PluginState) (kernelv1.PluginState, bool) {
	switch s {
	case PluginOff:
		return kernelv1.PluginState_PLUGIN_STATE_OFF, true
	case PluginStarting:
		return kernelv1.PluginState_PLUGIN_STATE_STARTING, true
	case PluginActive:
		return kernelv1.PluginState_PLUGIN_STATE_ACTIVE, true
	case PluginPaused:
		return kernelv1.PluginState_PLUGIN_STATE_PAUSED, true
	case PluginFailed:
		return kernelv1.PluginState_PLUGIN_STATE_FAILED, true
	case PluginIncompatible:
		return kernelv1.PluginState_PLUGIN_STATE_INCOMPATIBLE, true
	}
	return kernelv1.PluginState_PLUGIN_STATE_UNSPECIFIED, false
}

// PluginInfo 是一个插件的状态快照，字段与契约中的 PluginInfo 一一对应。
type PluginInfo struct {
	Name                string
	PluginID            string
	State               PluginState
	Reason              string
	AutoPaused          bool
	ConsecutiveFailures int32
	Launches            int32
	InBackoff           bool
	Disabled            bool
}

// TaskInfo 是一个调度任务的快照。NextRunNs 为 nil 表示没有可预期的下一次触发（任务未启用、计算失败或日历不可用等，由适配器判定）。
type TaskInfo struct {
	ID             string
	Handler        string
	Enabled        bool
	TriggerSummary string
	NextRunNs      *int64
}

// TaskRun 是一次任务触发的运行记录。StartedAtNs / FinishedAtNs 为 nil 表示没有该时刻；Status 原样透传。
type TaskRun struct {
	RunID          string
	ScheduledForNs int64
	StartedAtNs    *int64
	FinishedAtNs   *int64
	Status         string
	Reason         string
}

// AuditRecord 是审计链里的一条记录；Payload 是已脱敏的规范化 JSON，Hash 是原始 32 字节哈希（服务端编码为十六进制）。
type AuditRecord struct {
	Seq     int64
	TsNs    int64
	Actor   string
	Action  string
	Payload []byte
	Hash    []byte
}

// AuditVerification 是一次链校验的结果。Valid 为 false 时 FailedSeq 与 Reason 描述首个出错的记录。
type AuditVerification struct {
	Valid       bool
	RecordCount int64
	TailSeq     int64
	TailHash    []byte
	FailedSeq   int64
	Reason      string
}

// internalError 把数据来源的读取错误映射为 Connect 错误：取消与超时是 CodeCanceled，其余是 CodeInternal，
// 细节只写日志，不回显给客户端。读取失败是“未知”，绝不报成空结果。
func (h *kernelHandler) internalError(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return connect.NewError(connect.CodeCanceled, errors.New("请求已取消"))
	}
	h.s.log.Error(op+"失败", "err", err)
	return connect.NewError(connect.CodeInternal, errors.New(op+"失败"))
}

func haltToProto(h HaltState) *kernelv1.HaltState {
	return &kernelv1.HaltState{Halted: h.Halted, SinceNs: h.SinceNs, Reason: h.Reason, ByClient: h.ByClient}
}

// limitOrDefault 校验 limit：0 取 def，1 到 upper 有效，其余（负数或大于 upper）越界返回 false，不截断。
func limitOrDefault(limit int32, def, upper int) (int, bool) {
	switch {
	case limit == 0:
		return def, true
	case limit < 0 || int(limit) > upper:
		return 0, false
	}
	return int(limit), true
}

// ListPlugins 返回全部插件的状态快照，按 name 升序（字节序）。
func (h *kernelHandler) ListPlugins(_ context.Context, _ *connect.Request[kernelv1.ListPluginsRequest]) (*connect.Response[kernelv1.ListPluginsResponse], error) {
	plugins := slices.Clone(h.s.opts.Plugins.ListPlugins())
	slices.SortStableFunc(plugins, func(a, b PluginInfo) int { return strings.Compare(a.Name, b.Name) })
	out := make([]*kernelv1.PluginInfo, 0, len(plugins))
	for _, p := range plugins {
		state, known := pluginStateToProto(p.State)
		if !known {
			h.s.log.Error("插件状态不被识别，按未知返回", "plugin", p.Name, "state", string(p.State))
		}
		out = append(out, &kernelv1.PluginInfo{
			Name: p.Name, PluginId: p.PluginID, State: state, Reason: p.Reason, AutoPaused: p.AutoPaused,
			ConsecutiveFailures: p.ConsecutiveFailures, Launches: p.Launches, InBackoff: p.InBackoff, Disabled: p.Disabled,
		})
	}
	return connect.NewResponse(&kernelv1.ListPluginsResponse{Plugins: out}), nil
}

// ListTasks 返回调度器里注册的全部任务，按 id 升序（字节序）。未启用任务与非正的 next_run_ns 一律不设置 next_run_ns。
func (h *kernelHandler) ListTasks(ctx context.Context, _ *connect.Request[kernelv1.ListTasksRequest]) (*connect.Response[kernelv1.ListTasksResponse], error) {
	tasks, err := h.s.opts.Tasks.ListTasks(ctx)
	if err != nil {
		return nil, h.internalError("读取任务列表", err)
	}
	tasks = slices.Clone(tasks)
	slices.SortStableFunc(tasks, func(a, b TaskInfo) int { return strings.Compare(a.ID, b.ID) })
	out := make([]*kernelv1.TaskInfo, 0, len(tasks))
	for _, t := range tasks {
		info := &kernelv1.TaskInfo{Id: t.ID, Handler: t.Handler, Enabled: t.Enabled, TriggerSummary: t.TriggerSummary}
		// 没有可预期的下一次触发时留空，绝不用 0 代替；未启用的任务无论适配器给了什么都不暴露。
		if t.Enabled && t.NextRunNs != nil && *t.NextRunNs > 0 {
			info.NextRunNs = t.NextRunNs
		}
		out = append(out, info)
	}
	return connect.NewResponse(&kernelv1.ListTasksResponse{Tasks: out}), nil
}

// ListTaskRuns 返回任务最近的运行记录，按 scheduled_for_ns 倒序。
func (h *kernelHandler) ListTaskRuns(ctx context.Context, req *connect.Request[kernelv1.ListTaskRunsRequest]) (*connect.Response[kernelv1.ListTaskRunsResponse], error) {
	taskID := req.Msg.GetTaskId()
	if taskID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("task_id 不能为空"))
	}
	limit, ok := limitOrDefault(req.Msg.GetLimit(), DefaultTaskRunsLimit, MaxTaskRunsLimit)
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("limit 必须在 0 到 500 之间（0 表示默认 50）"))
	}
	runs, err := h.s.opts.Tasks.ListTaskRuns(ctx, taskID, limit)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("任务不存在"))
	case errors.Is(err, ErrInvalidArgument):
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("task_id 格式不合法"))
	case err != nil:
		return nil, h.internalError("读取运行记录", err)
	}
	if len(runs) > limit {
		// 数据来源违约返回了超过 limit 条：不静默放大响应，按未知处理。
		h.s.log.Error("读取运行记录失败", "err", "数据来源返回的条数超过 limit", "limit", limit, "got", len(runs))
		return nil, connect.NewError(connect.CodeInternal, errors.New("读取运行记录失败"))
	}
	out := make([]*kernelv1.TaskRun, 0, len(runs))
	for _, r := range runs {
		out = append(out, &kernelv1.TaskRun{
			RunId: r.RunID, ScheduledForNs: r.ScheduledForNs, StartedAtNs: r.StartedAtNs, FinishedAtNs: r.FinishedAtNs,
			Status: r.Status, Reason: r.Reason,
		})
	}
	return connect.NewResponse(&kernelv1.ListTaskRunsResponse{Runs: out}), nil
}

// ListAudit 分页读取审计链，排序与分页语义见契约 ListAuditRequest。
func (h *kernelHandler) ListAudit(ctx context.Context, req *connect.Request[kernelv1.ListAuditRequest]) (*connect.Response[kernelv1.ListAuditResponse], error) {
	afterSeq := req.Msg.GetAfterSeq()
	if afterSeq < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("after_seq 不能为负"))
	}
	limit, ok := limitOrDefault(req.Msg.GetLimit(), DefaultAuditLimit, MaxAuditLimit)
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("limit 必须在 0 到 1000 之间（0 表示默认 100）"))
	}
	descending := req.Msg.GetDescending()
	if descending {
		afterSeq = 0 // 降序时 after_seq 被忽略
	}
	recs, err := h.s.opts.Audit.ListAudit(ctx, afterSeq, limit, descending)
	if err != nil {
		return nil, h.internalError("读取审计记录", err)
	}
	if len(recs) > limit {
		h.s.log.Error("读取审计记录失败", "err", "数据来源返回的条数超过 limit", "limit", limit, "got", len(recs))
		return nil, connect.NewError(connect.CodeInternal, errors.New("读取审计记录失败"))
	}
	out := make([]*kernelv1.AuditRecord, 0, len(recs))
	for _, r := range recs {
		out = append(out, &kernelv1.AuditRecord{
			Seq: r.Seq, TsNs: r.TsNs, Actor: r.Actor, Action: r.Action, PayloadJson: string(r.Payload), HashHex: hex.EncodeToString(r.Hash),
		})
	}
	return connect.NewResponse(&kernelv1.ListAuditResponse{Records: out}), nil
}

// VerifyAudit 校验审计链。链校验不通过是正常响应（valid = false），只有数据来源返回错误（读库等 I/O 失败）才是 CodeInternal。
func (h *kernelHandler) VerifyAudit(ctx context.Context, _ *connect.Request[kernelv1.VerifyAuditRequest]) (*connect.Response[kernelv1.VerifyAuditResponse], error) {
	v, err := h.s.opts.Audit.VerifyAudit(ctx)
	if err != nil {
		return nil, h.internalError("校验审计链", err)
	}
	return connect.NewResponse(&kernelv1.VerifyAuditResponse{
		Valid: v.Valid, RecordCount: v.RecordCount, TailSeq: v.TailSeq, TailHashHex: hex.EncodeToString(v.TailHash),
		FailedSeq: v.FailedSeq, Reason: v.Reason,
	}), nil
}

// GetHalt 返回当前全局急停状态。
func (h *kernelHandler) GetHalt(_ context.Context, _ *connect.Request[kernelv1.GetHaltRequest]) (*connect.Response[kernelv1.GetHaltResponse], error) {
	return connect.NewResponse(&kernelv1.GetHaltResponse{Halt: haltToProto(h.s.opts.Halt.HaltState())}), nil
}

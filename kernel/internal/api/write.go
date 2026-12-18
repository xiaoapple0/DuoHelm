package api

import (
	"context"
	"errors"
	"slices"
	"unicode"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

const (
	// MaxHaltReasonBytes 是 Halt / Resume 的 reason 的字节数上限；超过视为越界（不截断）。
	MaxHaltReasonBytes = 256

	// ActorUser 是客户端发起的写操作在审计里的 actor。
	ActorUser = "user"

	// 插件写操作写入审计的 action。
	auditPluginStart = "plugin.start"
	auditPluginStop  = "plugin.stop"
	auditPluginPause = "plugin.pause"
)

// 插件控制器（[PluginController]）可预期的错误，由适配器返回（可用 %w 包装），服务端映射为 CodeFailedPrecondition。
// 数据来源不存在该插件时返回 [ErrNotFound]（CodeNotFound）。
var (
	// ErrAlreadyRunning：Start 时插件已在 starting / active。
	ErrAlreadyRunning = errors.New("api: 插件已在运行")
	// ErrNotRunning：Pause 时插件不在 starting / active。
	ErrNotRunning = errors.New("api: 插件未在运行")
	// ErrNotStarted：Start 的静态判定失败。此时插件状态已更新为 failed 或 incompatible，原因在 [PluginInfo.Reason]。
	ErrNotStarted = errors.New("api: 插件未能启动")
)

// PluginController 提供插件的写操作与单个插件的状态快照。Plugin 必须是内存读取、不做 I/O。
// 插件不存在时全部方法返回 [ErrNotFound]。
type PluginController interface {
	// Plugin 返回插件当前的状态快照。StartPlugin / StopPlugin 的响应里 Disabled 由服务端按停用列表覆盖；PausePlugin 原样使用它给出的 Disabled。
	Plugin(name string) (PluginInfo, error)
	// Start 启动插件，返回 nil 表示已进入 starting。可预期错误为 [ErrAlreadyRunning] 与 [ErrNotStarted]。
	Start(ctx context.Context, name string) error
	// Stop 停止插件；在任何状态都可调用，已是 off 时什么都不做。
	Stop(ctx context.Context, name string) error
	// Pause 暂停插件。可预期错误为 [ErrNotRunning]。
	Pause(ctx context.Context, name string) error
}

// DisabledStore 持久化“用户停用的插件”列表（config 的 kernel 命名空间键 plugins.disabled）。
// 服务端保证对它的“读 → 改 → 写”整体串行化，实现不必自己再加锁。
type DisabledStore interface {
	// LoadDisabled 返回停用的插件名。键不存在是空列表；值不合法或读取失败返回错误（不当作空列表）。
	LoadDisabled(ctx context.Context) ([]string, error)
	// SaveDisabled 保存停用列表；服务端传入的 names 已排序、去重。
	SaveDisabled(ctx context.Context, names []string) error
}

// AuditWriter 写入审计记录。
type AuditWriter interface {
	// Record 追加一条审计；payload 的键值由服务端给出。
	Record(ctx context.Context, actor, action string, payload map[string]any) error
}

// HaltController 执行全局急停与解除。已处于目标状态时必须幂等：返回当前状态，不写库、不写审计、不发事件。
// 参数不合法（如 reason 含控制字符）时返回 [ErrInvalidArgument]（可用 %w 包装），服务端映射为 CodeInvalidArgument。
type HaltController interface {
	Halt(ctx context.Context, actor, client, reason string) (HaltState, error)
	Resume(ctx context.Context, actor, client, reason string) (HaltState, error)
}

// pluginName 校验请求里的插件名。只检查非空：是否存在由数据来源判定（[ErrNotFound]），不存在的名字不会进入停用列表。
func pluginName(name string) error {
	if name == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("name 不能为空"))
	}
	return nil
}

// normalizeDisabled 返回排好序、去重、不含空串的副本。
func normalizeDisabled(names []string) []string {
	out := slices.Clone(names)
	slices.Sort(out)
	out = slices.Compact(out)
	return slices.DeleteFunc(out, func(s string) bool { return s == "" })
}

func (h *kernelHandler) pluginError(op, name string, err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("插件不存在"))
	case errors.Is(err, ErrAlreadyRunning):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("插件已在运行"))
	case errors.Is(err, ErrNotRunning):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("插件未在运行，无法暂停"))
	}
	return h.internalError(op, err)
}

// snapshot 读取插件快照并按停用列表覆盖 Disabled。
func (h *kernelHandler) snapshot(name string, disabled bool, fallback PluginInfo) PluginInfo {
	info, err := h.s.opts.PluginCtl.Plugin(name)
	if err != nil {
		// 操作已生效而快照读取失败：退回操作前的快照，只更新不会变的信息。
		info = fallback
	}
	info.Disabled = disabled
	return info
}

func pluginToProto(h *kernelHandler, p PluginInfo) *kernelv1.PluginInfo {
	state, known := pluginStateToProto(p.State)
	if !known {
		h.s.log.Error("插件状态不被识别，按未知返回", "plugin", p.Name, "state", string(p.State))
	}
	return &kernelv1.PluginInfo{
		Name: p.Name, PluginId: p.PluginID, State: state, Reason: p.Reason, AutoPaused: p.AutoPaused,
		ConsecutiveFailures: p.ConsecutiveFailures, Launches: p.Launches, InBackoff: p.InBackoff, Disabled: p.Disabled,
	}
}

// recordPluginAudit 写一条“实际生效的插件操作”的审计（actor = user，payload 含 name、plugin_id、client，再并入 [WithAuditMeta] 注入的元数据，同名键以这三个服务端字段为准）。
func (h *kernelHandler) recordPluginAudit(ctx context.Context, action string, info PluginInfo) error {
	return h.s.opts.Recorder.Record(ctx, ActorUser, action, mergeAuditMeta(ctx, map[string]any{
		"name": info.Name, "plugin_id": info.PluginID, "client": ClientFrom(ctx),
	}))
}

// StartPlugin 启动插件，成功后把它移出停用列表。ErrNotStarted 时不移出（插件仍被视为用户想停用或尚未成功启动）。
func (h *kernelHandler) StartPlugin(ctx context.Context, req *connect.Request[kernelv1.StartPluginRequest]) (*connect.Response[kernelv1.StartPluginResponse], error) {
	name := req.Msg.GetName()
	if err := pluginName(name); err != nil {
		return nil, err
	}
	// 操作与停用列表的读改写整体在锁内，避免同一插件的 Start / Stop 或不同插件的写入交错造成丢更新。
	h.s.pluginMu.Lock()
	defer h.s.pluginMu.Unlock()

	before, err := h.s.opts.PluginCtl.Plugin(name)
	if err != nil {
		return nil, h.pluginError("读取插件状态", name, err)
	}
	list, err := h.s.opts.Disabled.LoadDisabled(ctx)
	if err != nil {
		return nil, h.internalError("读取停用列表", err)
	}
	listed := slices.Contains(list, name)

	if err := h.s.opts.PluginCtl.Start(ctx, name); err != nil {
		if errors.Is(err, ErrNotStarted) {
			// 状态已变为 failed / incompatible：把原因带给客户端，客户端随后 ListPlugins 能看到新状态。
			reason := h.snapshot(name, listed, before).Reason
			if reason == "" {
				reason = "未提供原因"
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("插件未能启动："+reason))
		}
		return nil, h.pluginError("启动插件", name, err)
	}

	// 操作已生效：之后的持久化与审计不再受客户端取消影响。
	ctx = context.WithoutCancel(ctx)
	var persistErr error
	if listed {
		persistErr = h.s.opts.Disabled.SaveDisabled(ctx, normalizeDisabled(slices.DeleteFunc(slices.Clone(list), func(s string) bool { return s == name })))
		if persistErr != nil {
			h.s.log.Error("保存停用列表失败", "plugin", name, "err", persistErr)
		}
	}
	info := h.snapshot(name, listed && persistErr != nil, before)
	auditErr := h.recordPluginAudit(ctx, auditPluginStart, info)
	if auditErr != nil {
		h.s.log.Error("写插件审计失败", "action", auditPluginStart, "plugin", name, "err", auditErr)
	}
	if persistErr != nil || auditErr != nil {
		return nil, effectiveError("插件已启动", "停用状态未能清除，重启后仍会保持停用", persistErr, auditErr)
	}
	return connect.NewResponse(&kernelv1.StartPluginResponse{Plugin: pluginToProto(h, info)}), nil
}

// StopPlugin 停止插件并把它加入停用列表。已是 off 且已在列表中时是幂等空操作：返回当前快照，不写配置、不写审计；
// 已是 off 但不在列表中（例如启动失败后）时，只加入列表并写审计。
func (h *kernelHandler) StopPlugin(ctx context.Context, req *connect.Request[kernelv1.StopPluginRequest]) (*connect.Response[kernelv1.StopPluginResponse], error) {
	name := req.Msg.GetName()
	if err := pluginName(name); err != nil {
		return nil, err
	}
	h.s.pluginMu.Lock()
	defer h.s.pluginMu.Unlock()

	before, err := h.s.opts.PluginCtl.Plugin(name)
	if err != nil {
		return nil, h.pluginError("读取插件状态", name, err)
	}
	list, err := h.s.opts.Disabled.LoadDisabled(ctx)
	if err != nil {
		return nil, h.internalError("读取停用列表", err)
	}
	listed := slices.Contains(list, name)
	if before.State == PluginOff && listed {
		before.Disabled = true
		return connect.NewResponse(&kernelv1.StopPluginResponse{Plugin: pluginToProto(h, before)}), nil
	}

	if err := h.s.opts.PluginCtl.Stop(ctx, name); err != nil {
		return nil, h.pluginError("停止插件", name, err)
	}

	ctx = context.WithoutCancel(ctx)
	var persistErr error
	if !listed {
		persistErr = h.s.opts.Disabled.SaveDisabled(ctx, normalizeDisabled(append(slices.Clone(list), name)))
		if persistErr != nil {
			h.s.log.Error("保存停用列表失败", "plugin", name, "err", persistErr)
		}
	}
	info := h.snapshot(name, listed || persistErr == nil, before)
	auditErr := h.recordPluginAudit(ctx, auditPluginStop, info)
	if auditErr != nil {
		h.s.log.Error("写插件审计失败", "action", auditPluginStop, "plugin", name, "err", auditErr)
	}
	if persistErr != nil || auditErr != nil {
		return nil, effectiveError("插件已停用", "停用状态未能保存，重启后会重新启用", persistErr, auditErr)
	}
	return connect.NewResponse(&kernelv1.StopPluginResponse{Plugin: pluginToProto(h, info)}), nil
}

// PausePlugin 暂停插件。不持久化：重启后按是否在停用列表决定。
func (h *kernelHandler) PausePlugin(ctx context.Context, req *connect.Request[kernelv1.PausePluginRequest]) (*connect.Response[kernelv1.PausePluginResponse], error) {
	name := req.Msg.GetName()
	if err := pluginName(name); err != nil {
		return nil, err
	}
	before, err := h.s.opts.PluginCtl.Plugin(name)
	if err != nil {
		return nil, h.pluginError("读取插件状态", name, err)
	}
	if err := h.s.opts.PluginCtl.Pause(ctx, name); err != nil {
		return nil, h.pluginError("暂停插件", name, err)
	}
	ctx = context.WithoutCancel(ctx)
	info := h.snapshot(name, before.Disabled, before)
	if err := h.recordPluginAudit(ctx, auditPluginPause, info); err != nil {
		h.s.log.Error("写插件审计失败", "action", auditPluginPause, "plugin", name, "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("插件已暂停，但审计记录写入失败"))
	}
	return connect.NewResponse(&kernelv1.PausePluginResponse{Plugin: pluginToProto(h, info)}), nil
}

// effectiveError 构造“操作已生效，但随后的持久化或审计失败”的错误：状态变化不回滚，错误信息写明已发生与未完成的部分。
func effectiveError(done, persistMsg string, persistErr, auditErr error) error {
	msg := done
	if persistErr != nil {
		msg += "，但" + persistMsg
	}
	if auditErr != nil {
		if persistErr != nil {
			msg += "；审计记录也写入失败"
		} else {
			msg += "，但审计记录写入失败"
		}
	}
	return connect.NewError(connect.CodeInternal, errors.New(msg))
}

// checkReason 校验 Halt / Resume 的 reason：最长 256 字节（越界不截断），且不得含控制字符（unicode.IsControl，含换行、制表符、NUL、ESC、DEL 与 C1），
// 与 halt.Controller 的校验同一口径，避免非法值穿过 API 后被急停控制器拒绝、再被误报为 Internal。
// 合法 UTF-8 由 protobuf 的字符串字段编解码保证（非法值到不了这里）。
func checkReason(reason string) error {
	if len(reason) > MaxHaltReasonBytes {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("reason 最长 256 字节"))
	}
	for _, r := range reason {
		if unicode.IsControl(r) {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("reason 不得含控制字符"))
		}
	}
	return nil
}

// haltError 映射急停控制器返回的错误：适配器返回 [ErrInvalidArgument]（纵深防御，如适配器把 halt.ErrInvalid 转成它）为 InvalidArgument，
// 其余按 [kernelHandler.internalError]（取消 / 超时为 Canceled，其他为 Internal）；底层错误文本都不回显给客户端。
func (h *kernelHandler) haltError(op string, err error) error {
	if errors.Is(err, ErrInvalidArgument) {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("reason 不合法"))
	}
	return h.internalError(op, err)
}

// Halt 触发全局急停：转发给 [HaltController]，actor 固定为 user，client 取自请求头。幂等与审计由急停控制器负责。
func (h *kernelHandler) Halt(ctx context.Context, req *connect.Request[kernelv1.HaltRequest]) (*connect.Response[kernelv1.HaltResponse], error) {
	if err := checkReason(req.Msg.GetReason()); err != nil {
		return nil, err
	}
	st, err := h.s.opts.HaltCtl.Halt(ctx, ActorUser, ClientFrom(ctx), req.Msg.GetReason())
	if err != nil {
		return nil, h.haltError("触发急停", err)
	}
	return connect.NewResponse(&kernelv1.HaltResponse{Halt: haltToProto(st)}), nil
}

// Resume 解除全局急停。“解除需要人工确认”由客户端负责，API 不做交互。
func (h *kernelHandler) Resume(ctx context.Context, req *connect.Request[kernelv1.ResumeRequest]) (*connect.Response[kernelv1.ResumeResponse], error) {
	if err := checkReason(req.Msg.GetReason()); err != nil {
		return nil, err
	}
	st, err := h.s.opts.HaltCtl.Resume(ctx, ActorUser, ClientFrom(ctx), req.Msg.GetReason())
	if err != nil {
		return nil, h.haltError("解除急停", err)
	}
	return connect.NewResponse(&kernelv1.ResumeResponse{Halt: haltToProto(st)}), nil
}

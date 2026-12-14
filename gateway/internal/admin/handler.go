package admin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/xiaoapple0/duohelm/gateway/internal/auth"
	"github.com/xiaoapple0/duohelm/gateway/internal/guard"
	"github.com/xiaoapple0/duohelm/gateway/internal/server"
	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1/gatewayv1connect"
)

// handler 实现 GatewayAdminService。内部错误一律返回固定文案（底层错误可能含数据目录路径），详情只写本机日志。
type handler struct{ s *Server }

var _ gatewayv1connect.GatewayAdminServiceHandler = (*handler)(nil)

func internalErr(msg string) error { return connect.NewError(connect.CodeInternal, errors.New(msg)) }

// CreatePairingCode 生成配对码。配对码明文只放进响应，不进入日志与错误。
func (h *handler) CreatePairingCode(_ context.Context, req *connect.Request[gatewayv1.CreatePairingCodeRequest]) (*connect.Response[gatewayv1.CreatePairingCodeResponse], error) {
	s := h.s
	secs := req.Msg.GetTtlSeconds()
	if secs > maxTTLSeconds {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("ttl_seconds 必须在 0 到 3600 之间（0 表示默认值）"))
	}
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	issued, err := s.opts.Pairing.CreatePairingCode(time.Duration(secs) * time.Second)
	switch {
	case errors.Is(err, auth.ErrAlreadyPaired):
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("网关已配对一个内核，请先执行 unpair"))
	case err != nil:
		s.log.Error("生成配对码失败", "err", err)
		return nil, internalErr("生成配对码失败")
	}
	s.log.Info("已生成一次性配对码", "expires_at", issued.ExpiresAt.UTC())
	return connect.NewResponse(&gatewayv1.CreatePairingCodeResponse{
		PairingCode:           issued.Code.Reveal(),
		ServerCertFingerprint: s.opts.ServerFingerprint,
		ExpiresAtNs:           issued.ExpiresAt.UnixNano(),
		GatewayId:             s.opts.GatewayID,
	}), nil
}

// Unpair 解除配对：先作废配对码（等待在途 Pair 结束），再清空白名单，最后断开已建立的跨机连接。
// 清空白名单失败时不断开连接也不报成功：该内核仍在白名单里，调用方须重试。
func (h *handler) Unpair(_ context.Context, _ *connect.Request[gatewayv1.UnpairRequest]) (*connect.Response[gatewayv1.UnpairResponse], error) {
	s := h.s
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	s.opts.Pairing.Cancel()
	n, err := s.opts.Peers.ClearPeers()
	if err != nil {
		s.log.Error("清空已配对内核白名单失败", "err", err)
		return nil, internalErr("解除配对失败：无法持久化白名单")
	}
	s.opts.Isolator.Isolate()
	s.log.Info("已解除配对", "was_paired", n > 0)
	return connect.NewResponse(&gatewayv1.UnpairResponse{WasPaired: n > 0}), nil
}

// GetLocalStatus 汇总网关本机视角的完整状态。
func (h *handler) GetLocalStatus(_ context.Context, _ *connect.Request[gatewayv1.GetLocalStatusRequest]) (*connect.Response[gatewayv1.GetLocalStatusResponse], error) {
	o := &h.s.opts
	resp := &gatewayv1.GetLocalStatusResponse{
		GatewayId:             o.GatewayID,
		Version:               o.Version,
		ListenAddr:            o.CrossMachineAddr,
		ServerCertFingerprint: o.ServerFingerprint,
		ServerCertNotAfterNs:  o.ServerCertNotAfter.UnixNano(),
		PairingCodePending:    o.Pairing.Active(),
		State:                 safetyProto(o.Safety.Snapshot()),
		Guard:                 guardProto(o.Guard.Config()),
		Rejections:            rejectionsProto(o.Safety.Rejections()),
		Plugins:               sortedPlugins(o.Plugins.Plugins()),
	}
	if peers := o.Peers.Peers(); len(peers) > 0 {
		p := peers[0]
		resp.Paired = true
		resp.PairedKernelFingerprint = &p.Fingerprint
		resp.PairedKernelId = &p.KernelID
		resp.PairedAtNs = &p.PairedAtNs
	}
	if o.LastHeartbeat != nil {
		if at, ok := o.LastHeartbeat(); ok {
			ns := at.UnixNano()
			resp.LastHeartbeatAtNs = &ns
		}
	}
	return connect.NewResponse(resp), nil
}

// GetGuard 返回生效中的兜底限额配置。
func (h *handler) GetGuard(_ context.Context, _ *connect.Request[gatewayv1.GetGuardRequest]) (*connect.Response[gatewayv1.GetGuardResponse], error) {
	return connect.NewResponse(&gatewayv1.GetGuardResponse{Guard: guardProto(h.s.opts.Guard.Config())}), nil
}

// SetGuard 只允许调低限额：裁决与持久化都在 guard.Lower 里，这里只做协议映射。
// 未设置的字段保持不变；allowed_methods 消息已设置但为空表示清空白名单。
func (h *handler) SetGuard(_ context.Context, req *connect.Request[gatewayv1.SetGuardRequest]) (*connect.Response[gatewayv1.SetGuardResponse], error) {
	s := h.s
	var low guard.Lowering
	if req.Msg.MaxCallsPerMinute != nil {
		v := req.Msg.GetMaxCallsPerMinute()
		low.MaxCallsPerMinute = &v
	}
	if req.Msg.AllowedMethods != nil {
		methods := slices.Clone(req.Msg.GetAllowedMethods().GetMethods())
		if methods == nil {
			methods = []string{}
		}
		low.AllowedMethods = &methods
	}
	cfg, err := s.opts.Guard.Lower(low)
	switch {
	case errors.Is(err, guard.ErrWiden), errors.Is(err, guard.ErrInvalid):
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	case err != nil:
		s.log.Error("持久化兜底限额失败", "err", err)
		return nil, internalErr("持久化兜底限额失败，配置未改变")
	}
	s.log.Info("兜底限额已调低", "max_calls_per_minute", cfg.MaxCallsPerMinute, "allowed_methods", len(cfg.AllowedMethods))
	return connect.NewResponse(&gatewayv1.SetGuardResponse{Guard: guardProto(cfg)}), nil
}

// SetExecutionDisabled 设置本地“禁止执行”开关；持久化失败时返回错误，开关保持原值。
func (h *handler) SetExecutionDisabled(_ context.Context, req *connect.Request[gatewayv1.SetExecutionDisabledRequest]) (*connect.Response[gatewayv1.SetExecutionDisabledResponse], error) {
	s := h.s
	if err := s.opts.Guard.SetExecutionDisabled(req.Msg.GetDisabled()); err != nil {
		s.log.Error("持久化禁止执行开关失败", "err", err)
		return nil, internalErr("持久化禁止执行开关失败，开关未改变")
	}
	disabled := s.opts.Guard.ExecutionDisabled()
	s.log.Info("本地禁止执行开关已设置", "execution_disabled", disabled)
	return connect.NewResponse(&gatewayv1.SetExecutionDisabledResponse{ExecutionDisabled: disabled}), nil
}

func safetyProto(s server.Snapshot) *gatewayv1.SafetyState {
	return &gatewayv1.SafetyState{Isolated: s.Isolated, ExecutionDisabled: s.ExecutionDisabled, Halted: s.Halted}
}

func rejectionsProto(r server.Rejections) *gatewayv1.RejectionCounters {
	return &gatewayv1.RejectionCounters{
		Isolated: r.Isolated, Halted: r.Halted, ExecutionDisabled: r.ExecutionDisabled,
		NotAllowed: r.NotAllowed, RateLimited: r.RateLimited,
	}
}

func guardProto(c state.Config) *gatewayv1.GuardConfig {
	return &gatewayv1.GuardConfig{AllowedMethods: slices.Clone(c.AllowedMethods), MaxCallsPerMinute: c.MaxCallsPerMinute}
}

// sortedPlugins 返回按 name 升序排列的副本（不信任后端实现的排序）。
func sortedPlugins(ps []*gatewayv1.HostedPlugin) []*gatewayv1.HostedPlugin {
	out := slices.Clone(ps)
	slices.SortStableFunc(out, func(a, b *gatewayv1.HostedPlugin) int { return strings.Compare(a.GetName(), b.GetName()) })
	return out
}

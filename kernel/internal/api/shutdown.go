package api

import (
	"context"
	"errors"
	"regexp"
	"unicode"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

const (
	// MaxUpdateVersionBytes 是 Shutdown 的 update_to_version 的字节数上限；超过视为越界（不截断）。
	MaxUpdateVersionBytes = 64

	// AuditKernelShutdown 是 Shutdown 受理后写入审计的 action。
	AuditKernelShutdown = "kernel.shutdown"
)

// sha256Hex 匹配 64 位小写十六进制（大写、带前缀或空白都不接受：审计里的值必须能与发布清单逐字节比对）。
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ShutdownController 触发 daemon 的有序停机（与收到 SIGTERM 走同一条路径）。
// 只有本机回环控制 API（[Serve]）会注入它；[NewServiceHandler]（远程端口复用的服务实现）没有这个字段，
// 所以远程端口即使绕过了角色表也无法停机（纵深防御，见 [kernelHandler.Shutdown]）。
type ShutdownController interface {
	// RequestShutdown 登记停机请求并立即返回，不得等待停机完成：停机流程要关闭本服务，等待它会造成死锁。
	RequestShutdown(reason string)
}

// checkShutdownRequest 校验 Shutdown 请求：reason 与 Halt / Resume 同一口径（长度与控制字符），
// update_to_version 同样不得含控制字符且有长度上限，artifact_sha256 必须是 64 位小写十六进制且只能与 update_to_version 一起给出。
func checkShutdownRequest(m *kernelv1.ShutdownRequest) error {
	if err := checkReason(m.GetReason()); err != nil {
		return err
	}
	version, sum := m.GetUpdateToVersion(), m.GetArtifactSha256()
	if len(version) > MaxUpdateVersionBytes {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("update_to_version 最长 64 字节"))
	}
	for _, r := range version {
		if unicode.IsControl(r) {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("update_to_version 不得含控制字符"))
		}
	}
	if sum != "" {
		if version == "" {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("给出 artifact_sha256 时必须同时给出 update_to_version"))
		}
		if !sha256Hex.MatchString(sum) {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("artifact_sha256 必须是 64 位小写十六进制"))
		}
	}
	return nil
}

// Shutdown 先把 kernel.shutdown 审计写入审计链，成功后才触发有序停机；审计写入失败返回 Internal 且不停机。
// 停机一旦受理，之后的调用幂等返回 already_in_progress，不重复写审计。
// 没有注入 [ShutdownController]（远程端口复用的服务实现）时一律返回 PermissionDenied，且不写审计、不停机。
func (h *kernelHandler) Shutdown(ctx context.Context, req *connect.Request[kernelv1.ShutdownRequest]) (*connect.Response[kernelv1.ShutdownResponse], error) {
	ctrl := h.s.opts.Shutdown
	if ctrl == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("Shutdown 只允许本机控制 API 调用"))
	}
	if err := checkShutdownRequest(req.Msg); err != nil {
		return nil, err
	}
	// 审计与受理标记整体在锁内：并发的两次调用只有一次写审计并触发停机。
	h.s.shutdownMu.Lock()
	defer h.s.shutdownMu.Unlock()
	if h.s.shutdownAccepted {
		return connect.NewResponse(&kernelv1.ShutdownResponse{AlreadyInProgress: true}), nil
	}
	payload := map[string]any{"client": ClientFrom(ctx)}
	if r := req.Msg.GetReason(); r != "" {
		payload["reason"] = r
	}
	if v := req.Msg.GetUpdateToVersion(); v != "" {
		payload["update_to_version"] = v
	}
	if s := req.Msg.GetArtifactSha256(); s != "" {
		payload["artifact_sha256"] = s
	}
	// 审计写入不受客户端取消影响：一旦开始写就写完，否则会出现“审计已落库但调用方以为失败”的分叉。
	if err := h.s.opts.Recorder.Record(context.WithoutCancel(ctx), ActorUser, AuditKernelShutdown, mergeAuditMeta(ctx, payload)); err != nil {
		h.s.log.Error("写 kernel.shutdown 审计失败，拒绝停机", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("kernel.shutdown 审计写入失败，未停机"))
	}
	h.s.shutdownAccepted = true
	h.s.log.Info("收到停机请求，开始有序停机", "client", ClientFrom(ctx), "reason", req.Msg.GetReason(), "update_to_version", req.Msg.GetUpdateToVersion())
	ctrl.RequestShutdown(req.Msg.GetReason())
	return connect.NewResponse(&kernelv1.ShutdownResponse{}), nil
}

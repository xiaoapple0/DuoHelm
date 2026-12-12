package api

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
)

// kernelHandler 实现 KernelService。未实现的方法继承 Unimplemented 版本，返回 CodeUnimplemented（M3.2b–d 逐个覆盖）。
type kernelHandler struct {
	kernelv1connect.UnimplementedKernelServiceHandler
	s *Server
}

// GetStatus 返回内核版本、API 契约版本、启动时刻、急停状态与插件 / 任务计数。
func (h *kernelHandler) GetStatus(ctx context.Context, _ *connect.Request[kernelv1.GetStatusRequest]) (*connect.Response[kernelv1.GetStatusResponse], error) {
	taskCount, err := h.s.opts.Tasks.TaskCount(ctx)
	if err != nil {
		// 读取失败是未知，不能报成 0 个任务；细节只进日志，不回显给客户端。
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, connect.NewError(connect.CodeCanceled, errors.New("请求已取消"))
		}
		h.s.log.Error("GetStatus 读取任务数量失败", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("读取任务数量失败"))
	}
	halt := h.s.opts.Halt.HaltState()
	pc := h.s.opts.Plugins.PluginCounts()
	return connect.NewResponse(&kernelv1.GetStatusResponse{
		KernelVersion: h.s.opts.KernelVersion,
		ApiVersion:    APIVersion,
		StartedAtNs:   h.s.startNs,
		Halt: &kernelv1.HaltState{
			Halted: halt.Halted, SinceNs: halt.SinceNs, Reason: halt.Reason, ByClient: halt.ByClient,
		},
		Plugins: &kernelv1.PluginCounts{
			Off: pc.Off, Starting: pc.Starting, Active: pc.Active, Paused: pc.Paused, Failed: pc.Failed, Incompatible: pc.Incompatible,
		},
		TaskCount: int32(min(max(taskCount, 0), 1<<31-1)),
	}), nil
}

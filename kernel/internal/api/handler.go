package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
)

// kernelHandler 实现 KernelService。只读查询在 query.go，写操作在 write.go，事件流 WatchEvents 在 events.go。
type kernelHandler struct {
	kernelv1connect.UnimplementedKernelServiceHandler
	s *Server
}

// GetStatus 返回内核版本、API 契约版本、启动时刻、急停状态与插件 / 任务计数。
func (h *kernelHandler) GetStatus(ctx context.Context, _ *connect.Request[kernelv1.GetStatusRequest]) (*connect.Response[kernelv1.GetStatusResponse], error) {
	taskCount, err := h.s.opts.Tasks.TaskCount(ctx)
	if err != nil {
		// 读取失败是未知，不能报成 0 个任务；细节只进日志，不回显给客户端。
		return nil, h.internalError("读取任务数量", err)
	}
	halt := h.s.opts.Halt.HaltState()
	pc := h.s.opts.Plugins.PluginCounts()
	return connect.NewResponse(&kernelv1.GetStatusResponse{
		KernelVersion: h.s.opts.KernelVersion,
		ApiVersion:    APIVersion,
		StartedAtNs:   h.s.startNs,
		Halt:          haltToProto(halt),
		Plugins: &kernelv1.PluginCounts{
			Off: pc.Off, Starting: pc.Starting, Active: pc.Active, Paused: pc.Paused, Failed: pc.Failed, Incompatible: pc.Incompatible,
		},
		TaskCount: int32(min(max(taskCount, 0), 1<<31-1)),
	}), nil
}

// HandlerOptions 是 [NewServiceHandler] 的参数：服务实现所需的数据来源、执行方与注入项，不含监听、状态文件与鉴权相关的内容。
// 字段含义与 [Options] 的同名字段完全一致；各数据来源与执行方全部必填。
type HandlerOptions struct {
	// KernelVersion 是 GetStatus 返回的内核版本串。
	KernelVersion string
	// StartedAt 是内核启动时刻；零值表示用构造时 Clock 的当前时间。
	StartedAt time.Time
	// Clock 取当前时间；nil 为 [SystemClock]。
	Clock Clock
	// Logger 记录服务日志；nil 丢弃全部日志。
	Logger *slog.Logger

	Halt    HaltReader
	Plugins PluginReader
	Tasks   TaskReader
	Audit   AuditReader

	PluginCtl PluginController
	Disabled  DisabledStore
	Recorder  AuditWriter
	HaltCtl   HaltController

	Events    EventSource
	Gateways  GatewayController
	Watchlist WatchlistController

	// PluginLock 串行化 StartPlugin / StopPlugin；nil 为 handler 自带的互斥锁。
	// 与本机控制 API（[Serve]）共用同一份停用列表时必须传与 [Options.PluginLock] 同一把锁。
	PluginLock sync.Locker
	// WatchlistLock 串行化 UpdateWatchlist 及其审计；nil 为 handler 自带的互斥锁。
	// 与本机控制 API（[Serve]）共用同一份自选名单时必须传与 [Options.WatchlistLock] 同一把锁。
	WatchlistLock sync.Locker
	// StreamContext 被取消时，经本 handler 打开的服务端流（WatchEvents）与网关写操作随之结束；nil 表示永不取消。
	// 调用方在关闭自己的 http.Server 之前必须先取消它，否则 http.Server.Shutdown 会一直等到长期不结束的流自己断开。
	StreamContext context.Context
}

// Validate 检查必填项，不修改接收者；[NewServiceHandler] 在同样不通过时会 panic，调用方可以先用它拿到错误。
func (o HandlerOptions) Validate() error { return o.validate() }

// validate 检查必填项并为 Clock 与 Logger 填默认值（接收者是副本时只影响副本，所以 [HandlerOptions.Validate] 不改动调用方的值）。
func (o *HandlerOptions) validate() error {
	switch {
	case o.Halt == nil:
		return errors.New("api: Halt 不能为空")
	case o.Plugins == nil:
		return errors.New("api: Plugins 不能为空")
	case o.Tasks == nil:
		return errors.New("api: Tasks 不能为空")
	case o.Audit == nil:
		return errors.New("api: Audit 不能为空")
	case o.PluginCtl == nil:
		return errors.New("api: PluginCtl 不能为空")
	case o.Disabled == nil:
		return errors.New("api: Disabled 不能为空")
	case o.Recorder == nil:
		return errors.New("api: Recorder 不能为空")
	case o.HaltCtl == nil:
		return errors.New("api: HaltCtl 不能为空")
	case o.Events == nil:
		return errors.New("api: Events 不能为空")
	case o.Gateways == nil:
		return errors.New("api: Gateways 不能为空")
	case o.Watchlist == nil:
		return errors.New("api: Watchlist 不能为空")
	}
	if o.Clock == nil {
		o.Clock = SystemClock
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return nil
}

// handlerOptions 取出 Options 里与服务实现相关的字段（Serve 与 NewServiceHandler 共用同一份服务实现）。
func (o *Options) handlerOptions() HandlerOptions {
	return HandlerOptions{
		KernelVersion: o.KernelVersion, StartedAt: o.StartedAt, Clock: o.Clock, Logger: o.Logger,
		Halt: o.Halt, Plugins: o.Plugins, Tasks: o.Tasks, Audit: o.Audit,
		PluginCtl: o.PluginCtl, Disabled: o.Disabled, Recorder: o.Recorder, HaltCtl: o.HaltCtl,
		Events: o.Events, Gateways: o.Gateways, Watchlist: o.Watchlist, PluginLock: o.PluginLock, WatchlistLock: o.WatchlistLock,
	}
}

// NewServiceHandler 构造 duohelm.kernel.v1.KernelService 的 HTTP handler，返回它应挂载的路径前缀与 handler。
// 它**只有服务实现**：没有监听、不写 apistate 状态文件，也**不含**任何 Host / Origin / Bearer 校验（[Serve] 的 guard）。
// 调用方（如远程网页管理）必须在它前面自行完成全部认证与请求防护，不得把它直接暴露到任何监听上。
// 本机控制 API 由 [Serve] 用同一份服务实现再套 guard 构成，两条路径的 RPC 行为一致。
//
// 客户端类型：请求 context 里没有 [WithClient] 标注时，取自 DuoHelm-Client 头（与 guard 同一口径，缺失为 unknown）；
// 前置层鉴权后应当用 [WithClient] 固定它，不信任客户端自报。审计元数据见 [WithAuditMeta]。
//
// opts 不通过 [HandlerOptions.Validate] 时 panic（与 http.ServeMux 对非法注册 panic 同属编程错误）。
func NewServiceHandler(opts HandlerOptions) (path string, h http.Handler) {
	if err := opts.validate(); err != nil {
		panic(err)
	}
	streamCtx := opts.StreamContext
	if streamCtx == nil {
		streamCtx = context.Background()
	}
	s := newService(opts.options(), streamCtx, func() {})
	path, base := s.kernelService(nil)
	return path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if _, ok := ctx.Value(clientKey{}).(string); !ok {
			ctx = WithClient(ctx, r.Header.Get(ClientHeader))
		}
		base.ServeHTTP(w, r.WithContext(ctx))
	})
}

// options 把 HandlerOptions 转成 Options（DataDir、ListenAddr 等监听相关字段留空，服务实现不使用它们）。
func (o HandlerOptions) options() Options {
	return Options{
		KernelVersion: o.KernelVersion, StartedAt: o.StartedAt, Clock: o.Clock, Logger: o.Logger,
		Halt: o.Halt, Plugins: o.Plugins, Tasks: o.Tasks, Audit: o.Audit,
		PluginCtl: o.PluginCtl, Disabled: o.Disabled, Recorder: o.Recorder, HaltCtl: o.HaltCtl,
		Events: o.Events, Gateways: o.Gateways, Watchlist: o.Watchlist, PluginLock: o.PluginLock, WatchlistLock: o.WatchlistLock,
	}
}

// newService 构造服务实现的共享状态（不含监听与状态文件）。opts 已经过校验并填好默认值。
// streamCtx 取消时所有服务端流结束；cancel 是 Server.Shutdown 用来取消它的函数。
func newService(opts Options, streamCtx context.Context, cancel context.CancelFunc) *Server {
	started := opts.StartedAt
	if started.IsZero() {
		started = opts.Clock.Now()
	}
	lock := opts.PluginLock
	if lock == nil {
		lock = &sync.Mutex{}
	}
	watchlistLock := opts.WatchlistLock
	if watchlistLock == nil {
		watchlistLock = &sync.Mutex{}
	}
	return &Server{
		opts: opts, log: opts.Logger, startNs: started.UnixNano(), serveDone: make(chan struct{}),
		pluginMu: lock, watchlistMu: watchlistLock, streamCtx: streamCtx, cancelStream: cancel,
	}
}

// kernelService 构造 KernelService 的 Connect handler；wrap 非 nil 时可以替换服务实现（测试用它注入阻塞流）。
func (s *Server) kernelService(wrap func(base kernelv1connect.KernelServiceHandler, s *Server) kernelv1connect.KernelServiceHandler) (string, http.Handler) {
	var base kernelv1connect.KernelServiceHandler = &kernelHandler{s: s}
	if wrap != nil {
		base = wrap(base, s)
	}
	return kernelv1connect.NewKernelServiceHandler(base, connect.WithReadMaxBytes(maxRequestBytes))
}

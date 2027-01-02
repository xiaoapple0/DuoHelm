package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

const (
	// DefaultListenAddr 是 [Options.ListenAddr] 的默认值：回环地址上的随机端口。
	DefaultListenAddr = "127.0.0.1:0"
	// APIVersion 是控制 API 契约版本（GetStatus 的 api_version），与 proto 注释中的整数常量一致。
	APIVersion = 1

	readHeaderTimeout = 10 * time.Second
	maxHeaderBytes    = 32 << 10
	// maxRequestBytes 限制单个请求消息的大小；控制 API 的请求都很小，不需要更大。
	maxRequestBytes = 1 << 20
)

// HaltReader 提供当前急停状态；实现必须是内存读取、不做 I/O（GetStatus、GetHalt 在请求路径上调用它）。
type HaltReader interface {
	HaltState() HaltState
}

// HaltState 是急停状态的快照，字段含义与契约中的 HaltState 一致。
type HaltState struct {
	Halted   bool
	SinceNs  int64
	Reason   string
	ByClient string
}

// PluginReader 提供插件的只读视图：按状态汇总的数量，以及每个插件的状态快照。实现必须是内存读取、不做 I/O。
type PluginReader interface {
	PluginCounts() PluginCounts
	// ListPlugins 返回全部插件的快照，顺序不限（服务端按 name 排序）。
	ListPlugins() []PluginInfo
}

// PluginCounts 是按状态汇总的插件数量，字段与契约中的 PluginCounts 一一对应。
type PluginCounts struct {
	Off, Starting, Active, Paused, Failed, Incompatible int32
}

// TaskReader 提供调度器的只读视图。读取失败一律返回错误（服务端映射为 CodeInternal，不当作 0 个任务或空列表）。
// 适配器用 [ErrNotFound] / [ErrInvalidArgument]（可以用 %w 包装）表示“目标不存在”与“参数不合法”。
type TaskReader interface {
	// TaskCount 返回注册的任务数量。
	TaskCount(ctx context.Context) (int, error)
	// ListTasks 返回全部任务，顺序不限（服务端按 id 排序）。
	ListTasks(ctx context.Context) ([]TaskInfo, error)
	// ListTaskRuns 返回任务最近的 limit 条运行记录，按 scheduled_for_ns 倒序（最新在前）。limit 已由服务端校验在 1 到 [MaxTaskRunsLimit]。
	// 任务不存在返回 [ErrNotFound]，task_id 格式不合法返回 [ErrInvalidArgument]。
	ListTaskRuns(ctx context.Context, taskID string, limit int) ([]TaskRun, error)
}

// AuditReader 提供审计链的只读视图。读取失败一律返回错误（服务端映射为 CodeInternal）。
type AuditReader interface {
	// ListAudit 分页读取审计记录：descending 为 false 时返回 seq 大于 afterSeq 的最早 limit 条（升序）；
	// 为 true 时忽略 afterSeq（服务端传 0），返回链尾最新的 limit 条（降序）。参数已由服务端校验（afterSeq ≥ 0，limit 在 1 到 [MaxAuditLimit]）。
	ListAudit(ctx context.Context, afterSeq int64, limit int, descending bool) ([]AuditRecord, error)
	// VerifyAudit 校验整条审计链。链校验不通过是正常结果（Valid 为 false，带 FailedSeq 与 Reason），只有读库等 I/O 失败才返回错误。
	VerifyAudit(ctx context.Context) (AuditVerification, error)
}

// Options 是 [Serve] 的参数。
type Options struct {
	// DataDir 是数据目录，状态文件写在 <DataDir>/api.json。必填，目录必须已存在。
	DataDir string
	// ListenAddr 是监听地址，只接受 IP 字面量 127.0.0.1 或 ::1 加端口；空值为 [DefaultListenAddr]。
	ListenAddr string
	// KernelVersion 是 GetStatus 返回的内核版本串。
	KernelVersion string
	// StartedAt 是内核启动时刻；零值表示用 Serve 被调用时 Clock 的当前时间。
	StartedAt time.Time
	// Clock 取当前时间；nil 为 [SystemClock]。
	Clock Clock
	// Logger 记录服务日志；nil 丢弃全部日志。日志里不会出现 Token。
	Logger *slog.Logger

	// 只读 RPC 的数据来源，全部必填。
	Halt    HaltReader
	Plugins PluginReader
	Tasks   TaskReader
	Audit   AuditReader

	// 写 RPC（M3.2c）的执行方，全部必填。
	// PluginCtl 执行插件启停暂停；Disabled 持久化停用列表；Recorder 写插件操作的审计（actor = user）；HaltCtl 执行急停与解除。
	PluginCtl PluginController
	Disabled  DisabledStore
	Recorder  AuditWriter
	HaltCtl   HaltController

	// Events 是事件流 WatchEvents（M3.2d）的订阅来源，必填。
	Events EventSource

	// Gateways 提供跨机网关的列表、配对与解除配对（Issue #85 G3b-1），必填。
	Gateways GatewayController

	// Watchlist 提供自选名单的读写（ListWatchlist、UpdateWatchlist），必填。
	Watchlist WatchlistController

	// RemoteAdmin 提供远程网页管理的本机管理面 RemoteAdminService（Issue #86 R3b）；nil 表示不挂载该服务（路径返回 404）。
	// 它只会被 Serve 挂在本机回环控制 API 上；NewServiceHandler（远程端口复用）不接受也不挂载它。
	RemoteAdmin RemoteAdminController

	// Shutdown 触发 daemon 的有序停机（Issue #87 P8.0，KernelService.Shutdown）；nil 表示不支持，Shutdown 一律返回 PermissionDenied。
	// 只有 Serve（本机回环控制 API）接受它；NewServiceHandler（远程端口复用）没有这个字段，远程永远不能停机。
	Shutdown ShutdownController

	// PluginLock 串行化 StartPlugin / StopPlugin（停用列表的读改写）；nil 为服务自带的互斥锁。
	// 同一进程里另有经 [NewServiceHandler] 构造的 handler 与本服务共用同一份停用列表时，必须传同一把锁，否则两边的读改写会丢更新。
	PluginLock sync.Locker

	// WatchlistLock 串行化 UpdateWatchlist 及其审计；nil 为服务自带的互斥锁。
	// 与经 [NewServiceHandler] 构造的 handler 共用同一份自选名单时必须传同一把锁，否则两边审计的先后可能与生效顺序相反。
	WatchlistLock sync.Locker

	// tokenSource 是 Token 随机源，nil 为 crypto/rand.Reader；仅供测试注入失败。
	tokenSource io.Reader
}

// Server 是运行中的控制 API 服务。用 [Serve] 创建，用 [Server.Shutdown] 停止。
type Server struct {
	opts    Options
	log     *slog.Logger
	state   apistate.State
	startNs int64
	hosts   map[string]bool

	httpSrv *http.Server

	// pluginMu 串行化 StartPlugin / StopPlugin：插件操作、停用列表的读改写与审计整体在锁内完成。
	pluginMu sync.Locker
	// watchlistMu 串行化 UpdateWatchlist：名单修改与审计整体在锁内完成。
	watchlistMu sync.Locker

	streamCtx    context.Context
	cancelStream context.CancelFunc

	serveDone chan struct{}
	serveErr  error // 在 serveDone 关闭之前写入

	// shutdownMu 串行化 Shutdown RPC 的“写审计 → 标记受理 → 触发停机”；shutdownAccepted 为 true 表示停机已受理。
	shutdownMu       sync.Mutex
	shutdownAccepted bool

	shutdownOnce sync.Once
	shutdownErr  error
}

// Serve 在回环地址上监听、生成会话 Token、写状态文件并开始服务，成功返回后即可接受请求。
// 任何一步失败都不会留下监听端口或状态文件。调用方必须在退出前调用 [Server.Shutdown]。
func Serve(opts Options) (*Server, error) {
	return serve(opts, nil)
}

// serve 是 Serve 的实现；wrap 非 nil 时可以替换 KernelService 的处理器（测试用它注入阻塞流）。
func serve(opts Options, wrap func(base kernelv1connect.KernelServiceHandler, s *Server) kernelv1connect.KernelServiceHandler) (*Server, error) {
	if err := validateOptions(&opts); err != nil {
		return nil, err
	}
	ap, err := parseLoopbackListenAddr(opts.ListenAddr)
	if err != nil {
		return nil, err
	}
	token, err := newToken(opts.tokenSource)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", ap.String())
	if err != nil {
		return nil, fmt.Errorf("api: 监听 %s: %w", ap, err)
	}
	// 监听成功后只在回环上：再核对一次实际地址，防止 Listen 的结果与预期不一致。
	actual, err := netip.ParseAddrPort(ln.Addr().String())
	if err != nil || !actual.Addr().IsLoopback() {
		_ = ln.Close()
		return nil, fmt.Errorf("api: 实际监听地址 %s 不是回环地址", ln.Addr())
	}

	streamCtx, cancelStream := context.WithCancel(context.Background())
	s := newService(opts, streamCtx, cancelStream)
	s.state = apistate.State{Addr: actual.String(), Token: token, PID: os.Getpid(), StartedAtNs: s.startNs}
	s.hosts = allowedHosts(actual.Port())

	mux := http.NewServeMux()
	path, h := s.kernelService(wrap)
	mux.Handle(path, h)
	if rp, rh, ok := s.remoteAdminService(); ok {
		mux.Handle(rp, rh)
	}

	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	s.httpSrv = &http.Server{
		Handler:           s.guard(mux),
		ReadHeaderTimeout: readHeaderTimeout, // 不设置 WriteTimeout / ReadTimeout：它们会截断服务端流
		MaxHeaderBytes:    maxHeaderBytes,
		Protocols:         &protocols,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}

	if err := apistate.Write(opts.DataDir, s.state); err != nil {
		_ = ln.Close()
		s.cancelStream()
		return nil, fmt.Errorf("api: 写状态文件: %w", err)
	}
	go func() {
		defer close(s.serveDone)
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.serveErr = err
			s.log.Error("控制 API 服务异常退出", "err", err)
		}
	}()
	s.log.Info("控制 API 已启动", "addr", s.state.Addr)
	return s, nil
}

func validateOptions(o *Options) error {
	if o.DataDir == "" {
		return errors.New("api: DataDir 不能为空")
	}
	ho := o.handlerOptions()
	if err := ho.validate(); err != nil {
		return err
	}
	o.Clock, o.Logger = ho.Clock, ho.Logger
	if o.ListenAddr == "" {
		o.ListenAddr = DefaultListenAddr
	}
	return nil
}

// parseLoopbackListenAddr 只接受 IP 字面量 127.0.0.1 或 ::1 加端口。主机名（包括 localhost）会经解析得到不可预期的地址，一律拒绝。
func parseLoopbackListenAddr(addr string) (netip.AddrPort, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("api: 监听地址 %q 必须是 IP 字面量加端口（如 127.0.0.1:0）: %w", addr, err)
	}
	ip := ap.Addr()
	if ip != netip.MustParseAddr("127.0.0.1") && ip != netip.IPv6Loopback() {
		return netip.AddrPort{}, fmt.Errorf("api: 监听地址 %q 不是回环地址（只允许 127.0.0.1 或 ::1）", addr)
	}
	return ap, nil
}

// newToken 生成 [apistate.TokenBytes] 字节随机数的 Base64URL（无填充）编码。
func newToken(src io.Reader) (string, error) {
	if src == nil {
		src = rand.Reader
	}
	b := make([]byte, apistate.TokenBytes)
	if _, err := io.ReadFull(src, b); err != nil {
		return "", fmt.Errorf("api: 生成会话 Token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// allowedHosts 是允许的 Host 头取值（小写）：只有这三种写法加实际监听端口。
func allowedHosts(port uint16) map[string]bool {
	p := fmt.Sprintf("%d", port)
	return map[string]bool{"127.0.0.1:" + p: true, "localhost:" + p: true, "[::1]:" + p: true}
}

// Addr 返回实际监听地址（如 127.0.0.1:43210）。
func (s *Server) Addr() string { return s.state.Addr }

// State 返回写入状态文件的内容（含 Token）。apistate.State 在任何格式化输出里都会屏蔽 Token，
// 但读取 State.Token 的调用方仍须自行保证不把它写进日志或错误信息。
func (s *Server) State() apistate.State { return s.state }

// Done 在服务循环退出后关闭；之后 [Server.Err] 可读。正常 Shutdown 之后也会关闭。
func (s *Server) Done() <-chan struct{} { return s.serveDone }

// Err 返回服务循环的异常退出原因；仅在 [Server.Done] 关闭之后才可读，正常停机返回 nil。
func (s *Server) Err() error {
	select {
	case <-s.serveDone:
		return s.serveErr
	default:
		return nil
	}
}

// StreamContext 返回从 ctx 派生、并在 [Server.Shutdown] 开始时被取消的 context。所有服务端流 handler 必须用它，
// 否则 Shutdown 会一直等到那条流自己结束。调用方必须在流结束时调用返回的 cancel。
// 取消经 context.AfterFunc 在独立 goroutine 里执行，所以 Shutdown 取消流级 context 之后，流 context 会很快（不保证同步）被取消。
func (s *Server) StreamContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.streamCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// Shutdown 有序停机：① 取消流级 context，让进行中的流立即结束；② http.Server.Shutdown(ctx)，ctx 到期仍未结束时强制关闭剩余连接；
// ③ 删除状态文件（只删自己写的那一份）。三步都会执行，返回各步错误的合并。重复调用返回第一次的结果。
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		s.cancelStream()
		var errs []error
		if err := s.httpSrv.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("api: 关闭 HTTP 服务: %w", err))
			if cerr := s.httpSrv.Close(); cerr != nil {
				errs = append(errs, fmt.Errorf("api: 强制关闭 HTTP 服务: %w", cerr))
			}
		}
		<-s.serveDone
		if err := apistate.Remove(s.opts.DataDir, s.state); err != nil {
			errs = append(errs, fmt.Errorf("api: 删除状态文件: %w", err))
		}
		s.shutdownErr = errors.Join(errs...)
		s.log.Info("控制 API 已停止")
	})
	return s.shutdownErr
}

package supervisor

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/internal/pluginipc"
)

// 业务调用：把一次拉起的已鉴权连接按契约交给内核里的其他模块。
//
// 这里的对象会交给调用方，调用方可能用 %v、%+v、%#v、%s 或 slog 把它们整个打印出来，而 fmt 用反射展开未导出字段、
// 并不调用字段的方法。所以它们一律不得用字符串、字节切片等可展开的字段保存会话 Token（或由它拼成的文本），
// 也不得引用含 Token 明文的 instance。

// liveConn 是一次拉起的可撤销连接：握手成功时创建，运行结束（清理之前）撤销。
type liveConn struct {
	cc grpc.ClientConnInterface
	// sanitize 脱敏并限长插件可控的文本。它是捕获了 pluginipc.Token 的闭包：打印本结构体只会得到函数地址。
	sanitize func(string) string
	ctx      context.Context // 撤销时取消
	cancel   context.CancelFunc
	streams  atomic.Int32 // 尚未释放关联资源的流的个数
}

func newLiveConn(cc grpc.ClientConnInterface, tok pluginipc.Token) *liveConn {
	ctx, cancel := context.WithCancel(context.Background())
	return &liveConn{
		cc:       cc,
		sanitize: func(s string) string { return sanitizeText(s, tok.Reveal()) },
		ctx:      ctx,
		cancel:   cancel,
	}
}

// revokeConn 让 c 失效：先在 mu 内摘下当前连接并唤醒等待者，释放 mu 后再取消它的 context。
// 所以看到 Done 关闭的人不会再从 [Manager.Conn] 拿到同一条连接。可重复调用。它不改 Status。
func (s *Supervisor) revokeConn(c *liveConn) {
	s.mu.Lock()
	if s.conn == c {
		s.conn = nil
		close(s.changed)
		s.changed = make(chan struct{})
	}
	s.mu.Unlock()
	c.cancel()
}

// PluginConn 是指向某个插件的业务连接，实现 [grpc.ClientConnInterface]，可直接交给生成的 gRPC 客户端。
// 它绑定一次拉起和一份契约：插件停用、重启或崩溃后永久失效，进行中的请求与流随之结束；用 [Manager.WaitConn] 取新的。
//
//   - 只能调用所绑定契约下的方法（/<契约名>.<服务>/<方法>），其他方法返回 [ErrContractNotCallable]。
//   - 只接受 StaticMethod、Header、Trailer、MaxCallRecvMsgSize、MaxCallSendMsgSize 与 WaitForReady 这几种调用选项，
//     其他（含 nil）在发请求前以 InvalidArgument 拒绝。
//   - 不设默认超时，不自动重试。
//   - 返回的错误只保留错误码与脱敏、限长后的文本，原错误链与 status details 不透传；因连接失效而中断的调用
//     满足 errors.Is(err, [ErrPluginUnavailable])。
//   - 响应消息与响应元数据由插件决定，原样透传、不脱敏：调用方不得把它们整条写入日志。
//   - 进程刚崩溃、托管层还没发现时，调用得到普通的 Unavailable，此时 Done 尚未关闭。调用方收到 Unavailable 后
//     应先等 Done 或自己的退避时间，再调用 WaitConn，不能立即循环重试。
type PluginConn struct {
	pluginID string
	contract string
	live     *liveConn
}

var _ grpc.ClientConnInterface = (*PluginConn)(nil)

// PluginID 返回清单里的插件 ID（不是在 [Manager] 里的登记名）。
func (c *PluginConn) PluginID() string { return c.pluginID }

// Done 返回连接失效时关闭的通道。
func (c *PluginConn) Done() <-chan struct{} { return c.live.ctx.Done() }

// Err 在连接有效时返回 nil，失效后返回 [ErrPluginUnavailable]。
func (c *PluginConn) Err() error {
	if c.live.ctx.Err() != nil {
		return ErrPluginUnavailable
	}
	return nil
}

// Invoke 实现一元调用。
func (c *PluginConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	if err := c.precheck(ctx, method, opts); err != nil {
		return err
	}
	callCtx, unbind := c.bind(ctx)
	defer unbind()
	return c.translate(ctx, c.live.cc.Invoke(callCtx, method, args, reply, opts...))
}

// NewStream 实现流式调用。返回的流在读到结束或错误（含 Header / SendMsg 返回的非 io.EOF 错误）、非服务端流的唯一响应
// 读完、ctx 取消或连接失效时释放资源。
//
// 流的 Context() 是发起调用的 ctx 加上连接有效期约束，不含鉴权元数据；流结束并释放资源后它处于已取消状态。
func (c *PluginConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	if err := c.precheck(ctx, method, opts); err != nil {
		return nil, err
	}
	callCtx, unbind := c.bind(ctx)
	c.live.streams.Add(1)
	live := c.live
	release := sync.OnceFunc(func() {
		unbind()
		live.streams.Add(-1)
	})
	// 调用方取消后不再读取、或连接失效时，没有人会读到结束：由 callCtx 的取消触发释放。
	context.AfterFunc(callCtx, release)
	inner, err := c.live.cc.NewStream(callCtx, desc, method, opts...)
	if err != nil {
		release()
		return nil, c.translate(ctx, err)
	}
	return &pluginStream{
		conn: c, callerCtx: ctx, ctx: callCtx, inner: inner, serverStreams: desc.ServerStreams, release: release,
	}, nil
}

// precheck 在发请求之前拒绝不属于本契约的方法、白名单外的调用选项，以及已失效的连接。
func (c *PluginConn) precheck(ctx context.Context, method string, opts []grpc.CallOption) error {
	if !methodOfContract(method, c.contract) {
		return &callError{
			code:  codes.InvalidArgument,
			msg:   fmt.Sprintf("%v: 方法 %q 不属于契约 %q", ErrContractNotCallable, method, c.contract),
			cause: ErrContractNotCallable,
		}
	}
	for _, o := range opts {
		// 白名单：带回调的选项能拿到未脱敏的错误（OnFinish）或带 Token 的请求 ctx（PerRPCCredentials），
		// grpc 升级新增的选项默认也被拒绝。
		switch o.(type) {
		case grpc.StaticMethodCallOption, grpc.HeaderCallOption, grpc.TrailerCallOption,
			grpc.MaxRecvMsgSizeCallOption, grpc.MaxSendMsgSizeCallOption, grpc.FailFastCallOption:
		default:
			return status.Errorf(codes.InvalidArgument, "supervisor: 不支持的 gRPC 调用选项 %T", o)
		}
	}
	if c.live.ctx.Err() != nil {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		return &callError{code: codes.Unavailable, msg: ErrPluginUnavailable.Error(), cause: ErrPluginUnavailable}
	}
	return nil
}

// methodOfContract 报告 method 是否形如 /<contract>.<服务名>/<方法名>，服务名与方法名都非空且不含点。
// 服务名不含点保证了“契约名是另一个契约名的前缀”时也不会越界（如用 duohelm 调 duohelm.plugin.v1 的方法）。
func methodOfContract(method, contract string) bool {
	rest, ok := strings.CutPrefix(method, "/"+contract+".")
	if !ok {
		return false
	}
	service, name, ok := strings.Cut(rest, "/")
	return ok && service != "" && name != "" && !strings.Contains(service, ".") && !strings.ContainsAny(name, "./")
}

// bind 返回同时受调用方 ctx 与连接有效期约束的 ctx；unbind 释放它。鉴权拦截器在它的子 ctx 上附加 Token，
// 返回的这条 ctx 本身不带。
func (c *PluginConn) bind(ctx context.Context) (callCtx context.Context, unbind func()) {
	callCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.live.ctx, cancel)
	// AfterFunc 在另一个协程里执行 cancel。precheck 之后连接可能刚好失效，这里同步取消，请求不会带着未取消的 ctx 发出。
	if c.live.ctx.Err() != nil {
		cancel()
	}
	return callCtx, func() {
		stop()
		cancel()
	}
}

// translate 把底层错误换成可交给调用方的错误：只留错误码与脱敏、限长后的文本。io.EOF 原样返回。
// callerCtx 是调用方自己的 ctx（不是 bind 出来的那条）：调用方取消或超时不能算作插件不可用。
func (c *PluginConn) translate(callerCtx context.Context, err error) error {
	if err == nil || err == io.EOF {
		return err
	}
	st, ok := status.FromError(err)
	if !ok {
		st = status.FromContextError(err)
	}
	code, msg := st.Code(), c.live.sanitize(st.Message())
	if code == codes.OK {
		code = codes.Unknown // 不能让一个错误变成 nil
	}
	if c.live.ctx.Err() != nil && callerCtx.Err() == nil && (code == codes.Canceled || code == codes.Unavailable) {
		return &callError{code: codes.Unavailable, msg: fmt.Sprintf("%v: %s", ErrPluginUnavailable, msg), cause: ErrPluginUnavailable}
	}
	return status.Error(code, msg)
}

// callError 是带固定错误值的 status 错误：status.Code(err) 得到 code，errors.Is(err, cause) 成立。
// msg 必须是已脱敏的文本；这里不保存原始错误。
type callError struct {
	code  codes.Code
	msg   string
	cause error
}

func (e *callError) Error() string              { return e.msg }
func (e *callError) Unwrap() error              { return e.cause }
func (e *callError) GRPCStatus() *status.Status { return status.New(e.code, e.msg) }

// pluginStream 包装底层流。底层流放在具名字段里、每个接口方法都显式实现：它的 Context() 能读到鉴权头，
// 错误文本未脱敏，都不能直接透传。
type pluginStream struct {
	conn          *PluginConn
	callerCtx     context.Context
	ctx           context.Context // bind 出来的那条，不含鉴权元数据
	inner         grpc.ClientStream
	serverStreams bool
	release       func()
}

var _ grpc.ClientStream = (*pluginStream)(nil)

func (s *pluginStream) Context() context.Context { return s.ctx }

func (s *pluginStream) Header() (metadata.MD, error) {
	md, err := s.inner.Header()
	// grpc 约定：从 Header 或 SendMsg 收到非 nil、非 io.EOF 的错误即表示流已结束，调用方可以不再读取。
	if err != nil && err != io.EOF {
		s.release()
	}
	return md, s.conn.translate(s.callerCtx, err)
}

func (s *pluginStream) Trailer() metadata.MD { return s.inner.Trailer() }

func (s *pluginStream) CloseSend() error { return s.conn.translate(s.callerCtx, s.inner.CloseSend()) }

func (s *pluginStream) SendMsg(m any) error {
	err := s.inner.SendMsg(m)
	// io.EOF 表示流已在传输层结束，调用方还要靠 RecvMsg 取得真实错误，此时不能释放。
	if err != nil && err != io.EOF {
		s.release()
	}
	return s.conn.translate(s.callerCtx, err)
}

func (s *pluginStream) RecvMsg(m any) error {
	err := s.inner.RecvMsg(m)
	if err != nil || !s.serverStreams {
		s.release()
	}
	return s.conn.translate(s.callerCtx, err)
}

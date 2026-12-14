package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
)

// 进程内模拟回声后端上报的插件信息。
const (
	echoPluginName    = "sim-echo-inproc"
	echoPluginID      = "cn.duohelm.sim.echo.inproc"
	echoPluginVersion = "0.1.0"
	// maxEchoDelay 限制 delay_ms，避免一个请求长期占住后端。
	maxEchoDelay = 10 * time.Second
)

// EchoBackend 是进程内的模拟回声后端：实现 duohelm.echo.v1.EchoService 与 duohelm.plugin.v1.PluginLifecycle，
// 行为与 plugins/sim-echo 的普通行为一致。它自己就是 [grpc.ClientConnInterface]，调用在进程内的内存通道里完成，
// 不拨号、不监听任何端口、不启动子进程。供测试以及“网关不托管真实插件进程”的部署使用。
type EchoBackend struct {
	closed    chan struct{}
	closeOnce sync.Once
}

// NewEchoBackend 创建进程内模拟回声后端。
func NewEchoBackend() *EchoBackend { return &EchoBackend{closed: make(chan struct{})} }

// Close 让后端停止：之后的 Conn 返回错误，进行中的调用以 Unavailable 结束。可重复调用。
func (b *EchoBackend) Close() { b.closeOnce.Do(func() { close(b.closed) }) }

func (b *EchoBackend) isClosed() bool {
	select {
	case <-b.closed:
		return true
	default:
		return false
	}
}

// Conn 返回后端自身作为连接；后端关闭后返回错误。
func (b *EchoBackend) Conn(ctx context.Context) (grpc.ClientConnInterface, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.isClosed() {
		return nil, errors.New("server: 回声后端已关闭")
	}
	return b, nil
}

// Plugins 返回唯一的模拟插件摘要；后端关闭后为 Stopped。
func (b *EchoBackend) Plugins() []*gatewayv1.HostedPlugin {
	st := gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_ACTIVE
	if b.isClosed() {
		st = gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_STOPPED
	}
	return []*gatewayv1.HostedPlugin{{Name: echoPluginName, PluginId: echoPluginID, PluginVersion: echoPluginVersion, State: st}}
}

// handler 处理一次调用：recv 读取内核发来的下一条消息（对端半关闭返回 io.EOF），send 发送一条应答。
type handler func(ctx context.Context, recv func() ([]byte, error), send func([]byte) error) error

// handlers 是后端支持的方法表，键为完整方法名。
func (b *EchoBackend) handlers() map[string]handler {
	return map[string]handler{
		echov1.EchoService_Echo_FullMethodName: unary(func(ctx context.Context, req *echov1.EchoRequest) (proto.Message, error) {
			if err := b.wait(ctx, req.GetDelayMs()); err != nil {
				return nil, err
			}
			return &echov1.EchoResponse{Message: req.GetMessage(), Pid: int64(os.Getpid())}, nil
		}, func() *echov1.EchoRequest { return &echov1.EchoRequest{} }),
		echov1.EchoService_EchoStream_FullMethodName: b.echoStream,
		pluginv1.PluginLifecycle_Handshake_FullMethodName: unary(func(context.Context, *pluginv1.HandshakeRequest) (proto.Message, error) {
			return &pluginv1.HandshakeResponse{
				ContractVersion: "1.0.0",
				Capabilities:    []string{"echo"},
				PluginId:        echoPluginID,
				PluginVersion:   echoPluginVersion,
				ContractVersions: map[string]string{
					"duohelm.plugin.v1": "1.0.0",
					"duohelm.echo.v1":   "1.0.0",
				},
			}, nil
		}, func() *pluginv1.HandshakeRequest { return &pluginv1.HandshakeRequest{} }),
		pluginv1.PluginLifecycle_Health_FullMethodName: unary(func(context.Context, *pluginv1.HealthRequest) (proto.Message, error) {
			return &pluginv1.HealthResponse{Ready: true, StatusMessage: "ok"}, nil
		}, func() *pluginv1.HealthRequest { return &pluginv1.HealthRequest{} }),
		// Shutdown 只确认、不真的停止后端：进程内后端的生命周期归网关所有。
		pluginv1.PluginLifecycle_Shutdown_FullMethodName: unary(func(context.Context, *pluginv1.ShutdownRequest) (proto.Message, error) {
			return &pluginv1.ShutdownResponse{}, nil
		}, func() *pluginv1.ShutdownRequest { return &pluginv1.ShutdownRequest{} }),
	}
}

// unary 把“一条请求一条应答”的处理函数适配成 [handler]。
func unary[Req proto.Message](fn func(context.Context, Req) (proto.Message, error), newReq func() Req) handler {
	return func(ctx context.Context, recv func() ([]byte, error), send func([]byte) error) error {
		data, err := recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return status.Error(codes.Internal, "回声后端：一元调用缺少请求消息")
			}
			return err
		}
		req := newReq()
		if err := proto.Unmarshal(data, req); err != nil {
			return status.Error(codes.InvalidArgument, "回声后端：请求消息无法解码")
		}
		resp, err := fn(ctx, req)
		if err != nil {
			return err
		}
		out, err := proto.Marshal(resp)
		if err != nil {
			return status.Error(codes.Internal, "回声后端：应答消息无法编码")
		}
		return send(out)
	}
}

func (b *EchoBackend) echoStream(ctx context.Context, recv func() ([]byte, error), send func([]byte) error) error {
	for {
		data, err := recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var req echov1.EchoStreamRequest
		if err := proto.Unmarshal(data, &req); err != nil {
			return status.Error(codes.InvalidArgument, "回声后端：请求消息无法解码")
		}
		if err := b.wait(ctx, req.GetDelayMs()); err != nil {
			return err
		}
		out, err := proto.Marshal(&echov1.EchoStreamResponse{Message: req.GetMessage(), Pid: int64(os.Getpid())})
		if err != nil {
			return status.Error(codes.Internal, "回声后端：应答消息无法编码")
		}
		if err := send(out); err != nil {
			return err
		}
	}
}

// wait 等待 delay_ms（上限 [maxEchoDelay]）；调用被取消或后端关闭时立即返回。
func (b *EchoBackend) wait(ctx context.Context, delayMs int64) error {
	if delayMs <= 0 {
		return nil
	}
	t := time.NewTimer(min(time.Duration(delayMs)*time.Millisecond, maxEchoDelay))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	case <-b.closed:
		return errBackendClosed
	}
}

var errBackendClosed = status.Error(codes.Unavailable, "回声后端已关闭")

// NewStream 实现 [grpc.ClientConnInterface]：在内存通道上跑 handler，调用方通过返回的流收发消息。
func (b *EchoBackend) NewStream(ctx context.Context, _ *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	if b.isClosed() {
		return nil, errBackendClosed
	}
	h, ok := b.handlers()[method]
	if !ok {
		return nil, status.Error(codes.Unimplemented, "回声后端：未实现的方法")
	}
	s := &memStream{ctx: ctx, closed: b.closed, req: make(chan []byte), resp: make(chan []byte), done: make(chan struct{})}
	go func() {
		defer close(s.done) // s.err 在关闭 done 之前写入
		s.err = h(ctx, s.serverRecv, s.serverSend)
	}()
	return s, nil
}

// Invoke 实现 [grpc.ClientConnInterface]：一元调用。
func (b *EchoBackend) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	cs, err := b.NewStream(ctx, &grpc.StreamDesc{}, method, opts...)
	if err != nil {
		return err
	}
	if err := cs.SendMsg(args); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if err := cs.CloseSend(); err != nil {
		return err
	}
	if err := cs.RecvMsg(reply); err != nil {
		return err
	}
	if err := cs.RecvMsg(&frame{}); !errors.Is(err, io.EOF) {
		return status.Error(codes.Internal, "回声后端：一元调用返回了多条应答")
	}
	return nil
}

// memStream 是 [grpc.ClientStream] 的进程内实现：req 与 resp 都是无缓冲通道，所以一端不读另一端就阻塞，
// 阻塞的两端都会因 ctx 取消或后端关闭而返回。
type memStream struct {
	ctx    context.Context
	closed <-chan struct{}
	req    chan []byte
	resp   chan []byte
	done   chan struct{}
	err    error // handler 的结果，done 关闭后才可读

	sendMu    sync.Mutex // 串行化 SendMsg 与 CloseSend，避免向已关闭的 req 发送
	sendEnded bool
}

func (s *memStream) Header() (metadata.MD, error) { return nil, nil }
func (s *memStream) Trailer() metadata.MD         { return nil }
func (s *memStream) Context() context.Context     { return s.ctx }

func (s *memStream) CloseSend() error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if !s.sendEnded {
		s.sendEnded = true
		close(s.req)
	}
	return nil
}

// SendMsg 发送一条请求；handler 已结束时返回 io.EOF，真实状态由 RecvMsg 给出（与 gRPC 一致）。
func (s *memStream) SendMsg(m any) error {
	data, err := marshalMsg(m)
	if err != nil {
		return err
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.sendEnded {
		return status.Error(codes.Internal, "回声后端：CloseSend 之后不能再发送")
	}
	select {
	case s.req <- data:
		return nil
	case <-s.done:
		return io.EOF
	case <-s.ctx.Done():
		return status.FromContextError(s.ctx.Err()).Err()
	case <-s.closed:
		return errBackendClosed
	}
}

// RecvMsg 接收一条应答；handler 正常结束返回 io.EOF，出错返回它的状态错误。
func (s *memStream) RecvMsg(m any) error {
	select {
	case data := <-s.resp:
		return unmarshalMsg(data, m)
	case <-s.done:
		if s.err != nil {
			return s.err
		}
		return io.EOF
	case <-s.ctx.Done():
		return status.FromContextError(s.ctx.Err()).Err()
	case <-s.closed:
		return errBackendClosed
	}
}

// serverRecv 与 serverSend 是 handler 一侧的收发。
func (s *memStream) serverRecv() ([]byte, error) {
	select {
	case data, ok := <-s.req:
		if !ok {
			return nil, io.EOF
		}
		return data, nil
	case <-s.ctx.Done():
		return nil, status.FromContextError(s.ctx.Err()).Err()
	case <-s.closed:
		return nil, errBackendClosed
	}
}

func (s *memStream) serverSend(data []byte) error {
	select {
	case s.resp <- data:
		return nil
	case <-s.ctx.Done():
		return status.FromContextError(s.ctx.Err()).Err()
	case <-s.closed:
		return errBackendClosed
	}
}

func marshalMsg(m any) ([]byte, error) {
	switch v := m.(type) {
	case *frame:
		return v.payload, nil
	case proto.Message:
		return proto.Marshal(v)
	}
	return nil, fmt.Errorf("server: 不支持的消息类型 %T", m)
}

func unmarshalMsg(data []byte, m any) error {
	switch v := m.(type) {
	case *frame:
		v.payload = data
		return nil
	case proto.Message:
		return proto.Unmarshal(data, v)
	}
	return fmt.Errorf("server: 不支持的消息类型 %T", m)
}

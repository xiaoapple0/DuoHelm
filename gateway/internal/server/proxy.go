package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/status"
)

// 转发层：网关对转发的方法（EchoService、PluginLifecycle 等）既不注册也不解析，所有不属于 GatewayControlService 的调用
// 都落入 gRPC 的 UnknownServiceHandler，经 [Server.forward] 把消息帧的原始字节原样交给 [Backend.Conn] 的连接。
// 因此后端换成真实插件进程时，内核看到的契约与本地运行完全一致。

// frame 是一条原样透传的 gRPC 消息（已去掉 gRPC 帧头与压缩）。
type frame struct{ payload []byte }

// rawCodec 对 *frame 做字节透传，其余消息（GatewayControlService 的 proto 消息）委托给标准 proto 编解码，
// 所以可以作为整个服务端的强制编解码器，也可作为转发到后端那一跳的单次调用编解码器。
type rawCodec struct{}

func (rawCodec) Name() string { return "proto" }

func (rawCodec) Marshal(v any) (mem.BufferSlice, error) {
	if f, ok := v.(*frame); ok {
		return mem.BufferSlice{mem.SliceBuffer(f.payload)}, nil
	}
	return protoCodec().Marshal(v)
}

func (rawCodec) Unmarshal(data mem.BufferSlice, v any) error {
	if f, ok := v.(*frame); ok {
		f.payload = data.Materialize() // 拷贝：data 的缓冲区在返回后会被回收
		return nil
	}
	return protoCodec().Unmarshal(data, v)
}

func protoCodec() encoding.CodecV2 {
	c := encoding.GetCodecV2("proto") // grpc 包自身已导入并注册
	if c == nil {
		panic("server: 未注册 proto 编解码器")
	}
	return c
}

// errBackendUnavailable 是后端不可用时对客户端的固定错误，不含底层错误文本。
func errBackendUnavailable() error {
	return status.Error(codes.Unavailable, "gateway: 后端不可用")
}

// sanitizeBackendErr 把后端返回的错误脱敏：只保留 gRPC 状态码，信息换成固定文本，丢弃状态详情与 trailer。
// 插件的错误文本可能带出凭据、路径或内部细节（例如连接串里的密码），网关不替它们担保，所以一概不转给内核。
// 不是 gRPC 状态的错误（连接层错误等）按 Unavailable 处理。
func sanitizeBackendErr(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return errBackendUnavailable()
	}
	c := st.Code()
	if c == codes.OK {
		c = codes.Internal
	}
	return status.Error(c, "gateway: 后端调用失败（"+c.String()+"）")
}

// gatewayNamespace 是网关自身契约的包前缀：落入转发层的这类方法一律不转发，不论白名单如何配置。
const gatewayNamespace = "/duohelm.gateway."

// forward 是 UnknownServiceHandler：把 stream 上的调用透传给后端。进入这里之前，拦截链已经完成认证与 Admit 裁决。
// 一元与流式调用都按双向流处理（线上格式相同）。后端的响应头与 trailer 不转发。
func (s *Server) forward(_ any, stream grpc.ServerStream) error {
	method, ok := grpc.MethodFromServerStream(stream)
	if !ok || strings.HasPrefix(method, gatewayNamespace) {
		return status.Error(codes.Unimplemented, "gateway: 未实现的方法")
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	conn, err := s.cfg.Backend.Conn(ctx)
	if err != nil || conn == nil {
		// 不记录底层错误文本：它可能带出凭据。
		if ctx.Err() == nil {
			s.log.Warn("后端不可用", slog.String("method", method))
		}
		return errBackendUnavailable()
	}
	// 出站 ctx 不携带内核发来的任何 metadata（grpc 不会自动把入站 metadata 转成出站）。
	cs, err := conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, method, grpc.ForceCodecV2(rawCodec{}))
	if err != nil {
		return sanitizeBackendErr(err)
	}

	upDone := make(chan error, 1)
	go func() { upDone <- pumpUp(stream, cs) }()
	downDone := make(chan error, 1)
	go func() { downDone <- pumpDown(cs, stream) }()

	for {
		select {
		case err := <-downDone:
			return sanitizeNil(err)
		case err := <-upDone:
			if err != nil {
				cancel() // 内核已断开或写后端失败：结束下行并以其结果为准
				return sanitizeNil(<-downDone)
			}
			upDone = nil // 上行正常结束（已 CloseSend），继续等后端应答完成
		}
	}
}

func sanitizeNil(err error) error {
	if err == nil {
		return nil
	}
	return sanitizeBackendErr(err)
}

// pumpUp 把内核发来的消息逐条送给后端；内核半关闭后对后端 CloseSend。
func pumpUp(in grpc.ServerStream, out grpc.ClientStream) error {
	for {
		f := &frame{}
		if err := in.RecvMsg(f); err != nil {
			if errors.Is(err, io.EOF) {
				return out.CloseSend()
			}
			return err
		}
		if err := out.SendMsg(f); err != nil {
			if errors.Is(err, io.EOF) {
				return nil // 后端已结束，真实状态由下行 RecvMsg 给出
			}
			return err
		}
	}
}

// pumpDown 把后端的应答逐条送回内核，后端正常结束返回 nil。
func pumpDown(in grpc.ClientStream, out grpc.ServerStream) error {
	for {
		f := &frame{}
		if err := in.RecvMsg(f); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := out.SendMsg(f); err != nil {
			return err
		}
	}
}

package server

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
)

func echoConn(t *testing.T) (*EchoBackend, grpc.ClientConnInterface) {
	t.Helper()
	b := NewEchoBackend()
	t.Cleanup(b.Close)
	cc, err := b.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return b, cc
}

func TestEchoBackendUnaryAndLifecycle(t *testing.T) {
	_, cc := echoConn(t)
	ctx := rpcCtx(t)
	var echo echov1.EchoResponse
	if err := cc.Invoke(ctx, echov1.EchoService_Echo_FullMethodName, &echov1.EchoRequest{Message: "hi"}, &echo); err != nil {
		t.Fatal(err)
	}
	if echo.GetMessage() != "hi" || echo.GetPid() != int64(os.Getpid()) {
		t.Fatalf("Echo = %+v", &echo)
	}
	var hs pluginv1.HandshakeResponse
	if err := cc.Invoke(ctx, pluginv1.PluginLifecycle_Handshake_FullMethodName, &pluginv1.HandshakeRequest{}, &hs); err != nil || hs.GetPluginId() != echoPluginID {
		t.Fatalf("Handshake = %+v, %v", &hs, err)
	}
	var h pluginv1.HealthResponse
	if err := cc.Invoke(ctx, pluginv1.PluginLifecycle_Health_FullMethodName, &pluginv1.HealthRequest{}, &h); err != nil || !h.GetReady() {
		t.Fatalf("Health = %+v, %v", &h, err)
	}
	var sd pluginv1.ShutdownResponse
	if err := cc.Invoke(ctx, pluginv1.PluginLifecycle_Shutdown_FullMethodName, &pluginv1.ShutdownRequest{}, &sd); err != nil {
		t.Fatalf("Shutdown 只确认: %v", err)
	}
	err := cc.Invoke(ctx, "/no.such.Service/Method", &echov1.EchoRequest{}, &echo)
	wantCode(t, err, codes.Unimplemented, "")
}

// 调用被取消时，延迟中的 Echo 立即结束；后端关闭时进行中的流以 Unavailable 结束，之后不再提供连接。
func TestEchoBackendCancelAndClose(t *testing.T) {
	b, cc := echoConn(t)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var out echov1.EchoResponse
	err := cc.Invoke(ctx, echov1.EchoService_Echo_FullMethodName, &echov1.EchoRequest{Message: "slow", DelayMs: 5000}, &out)
	wantCode(t, err, codes.DeadlineExceeded, "")

	stream, err := cc.NewStream(rpcCtx(t), &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, echov1.EchoService_EchoStream_FullMethodName)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.SendMsg(&echov1.EchoStreamRequest{Message: "a"}); err != nil {
		t.Fatal(err)
	}
	var first echov1.EchoStreamResponse
	if err := stream.RecvMsg(&first); err != nil || first.GetMessage() != "a" {
		t.Fatalf("回显 = %+v, %v", &first, err)
	}
	b.Close()
	err = stream.RecvMsg(&first)
	wantCode(t, err, codes.Unavailable, "")
	if _, err := b.Conn(context.Background()); err == nil {
		t.Fatal("关闭后的后端不应再提供连接")
	}
	_, err = cc.NewStream(rpcCtx(t), &grpc.StreamDesc{}, echov1.EchoService_Echo_FullMethodName)
	wantCode(t, err, codes.Unavailable, "")
	b.Close() // 幂等
}

// 半关闭后流正常结束；CloseSend 之后再发送是错误。
func TestEchoBackendStreamHalfClose(t *testing.T) {
	_, cc := echoConn(t)
	stream, err := cc.NewStream(rpcCtx(t), &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, echov1.EchoService_EchoStream_FullMethodName)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if err := stream.RecvMsg(&echov1.EchoStreamResponse{}); !errors.Is(err, io.EOF) {
		t.Fatalf("应正常结束，得到 %v", err)
	}
	if err := stream.SendMsg(&echov1.EchoStreamRequest{}); err == nil {
		t.Fatal("CloseSend 之后不应再能发送")
	}
}

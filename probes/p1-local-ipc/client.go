package main

// Go gRPC 客户端侧：受控拨号 + 鉴权拦截器 + 一元/双向流调用。

import (
	"context"
	"fmt"
	"net"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const (
	methodUnary = "/duohelm.probe.v1.Echo/Unary"
	methodBidi  = "/duohelm.probe.v1.Echo/Bidi"
)

var bidiDesc = &grpc.StreamDesc{StreamName: "Bidi", ClientStreams: true, ServerStreams: true}

// dialFunc 只拨号探针已校验过的本机端点，忽略 gRPC 传入的地址：
// 目标一律用 passthrough:///p1，避免 grpc.NewClient 默认触发 dns resolver，
// 也避开 gRPC 对 unix:///C:/... 这类 Windows 路径的 URL 解析歧义。
func dialFunc(transport, endpoint string) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		network := "tcp"
		if transport == "tcp" {
			// 第二道防线：即使上游漏了校验，也绝不向非 127.0.0.1 的地址拨号。
			if err := validateTCPEndpoint(endpoint); err != nil {
				return nil, err
			}
		}
		if transport == "uds" {
			network = "unix"
		}
		return d.DialContext(ctx, network, endpoint)
	}
}

// authCtx 给出站调用附加 authorization: Bearer <token>；token 为空表示不带任何 authorization。
func authCtx(ctx context.Context, token string) context.Context {
	if token == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

// newClient 创建带鉴权拦截器（一元与流式都覆盖）的连接。
func newClient(transport, endpoint, token string) (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///p1",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dialFunc(transport, endpoint)),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			return invoker(authCtx(ctx, token), method, req, reply, cc, opts...)
		}),
		grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			return streamer(authCtx(ctx, token), desc, cc, method, opts...)
		}),
	)
}

func callUnary(ctx context.Context, cc *grpc.ClientConn, payload string) (string, error) {
	var out wrapperspb.StringValue
	if err := cc.Invoke(ctx, methodUnary, wrapperspb.String(payload), &out); err != nil {
		return "", err
	}
	return out.Value, nil
}

// callBidi 在一条流上发送 msgs 并返回按序收到的回显。服务端拒绝时，状态码通常出现在第一次 Recv 上
// （NewStream 与 Send 可能成功，或 Send 返回 io.EOF），因此以 Recv 的错误为准。
func callBidi(ctx context.Context, cc *grpc.ClientConn, msgs []string) ([]string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := cc.NewStream(ctx, bidiDesc, methodBidi)
	if err != nil {
		return nil, err
	}
	var sendErr error
	sendDone := make(chan struct{})
	// 任何提前返回都先取消流再等发送协程退出，不留下仍在 SendMsg 的 goroutine。
	defer func() {
		cancel()
		<-sendDone
	}()
	go func() {
		defer close(sendDone)
		for _, m := range msgs {
			if err := st.SendMsg(wrapperspb.String(m)); err != nil {
				sendErr = err
				return
			}
		}
		sendErr = st.CloseSend() // 有序关闭：发完即半关闭，随后等服务端 EOF
	}()
	var got []string
	for {
		var out wrapperspb.StringValue
		err := st.RecvMsg(&out)
		if isEOF(err) {
			break
		}
		if err != nil {
			return got, err
		}
		got = append(got, out.Value)
	}
	<-sendDone
	if sendErr != nil && !isEOF(sendErr) {
		return got, fmt.Errorf("发送侧错误：%w", sendErr)
	}
	return got, nil
}

func makeMsgs(n int) []string {
	msgs := make([]string, n)
	for i := range msgs {
		msgs[i] = fmt.Sprintf("msg-%04d", i)
	}
	return msgs
}

// runAuthChecks 与 runRoundTrip 返回逐项检查结果。
func runAuthChecks(ctx context.Context, transport, endpoint, wrongToken string) []check {
	var out []check
	for _, tc := range []struct {
		name  string
		token string
	}{{"无 Token", ""}, {"错误 Token", wrongToken}} {
		cc, err := newClient(transport, endpoint, tc.token)
		if err != nil {
			out = append(out, fail(tc.name+"：创建客户端", err))
			continue
		}
		_, uerr := callUnary(ctx, cc, "x")
		out = append(out, verdict(tc.name+"一元调用被拒绝（UNAUTHENTICATED）", wantCode(uerr, codes.Unauthenticated)))
		_, serr := callBidi(ctx, cc, makeMsgs(3))
		out = append(out, verdict(tc.name+"双向流被拒绝（UNAUTHENTICATED）", wantCode(serr, codes.Unauthenticated)))
		_ = cc.Close()
	}
	return out
}

func runRoundTrip(ctx context.Context, transport, endpoint, token string, n int) []check {
	cc, err := newClient(transport, endpoint, token)
	if err != nil {
		return []check{fail("正确 Token：创建客户端", err)}
	}
	defer func() { _ = cc.Close() }()
	var out []check

	got, err := callUnary(ctx, cc, "hello")
	switch {
	case err != nil:
		out = append(out, fail("正确 Token 一元调用往返", err))
	case got != "echo:hello":
		out = append(out, fail("正确 Token 一元调用往返", fmt.Errorf("回显 %q", got)))
	default:
		out = append(out, pass("正确 Token 一元调用往返", ""))
	}

	big := strings.Repeat("x", 256<<10)
	got, err = callUnary(ctx, cc, big)
	switch {
	case err != nil:
		out = append(out, fail("256 KiB 大消息一元往返", err))
	case got != "echo:"+big:
		out = append(out, fail("256 KiB 大消息一元往返", fmt.Errorf("回显长度 %d，期望 %d", len(got), len(big)+5)))
	default:
		out = append(out, pass("256 KiB 大消息一元往返", ""))
	}

	msgs := makeMsgs(n)
	echoes, err := callBidi(ctx, cc, msgs)
	if err != nil {
		out = append(out, fail(fmt.Sprintf("双向流 %d 条消息往返", n), err))
	} else {
		out = append(out, verdict(fmt.Sprintf("双向流 %d 条消息往返（有序、无丢帧、有序关闭）", n), checkEchoes(msgs, echoes)))
	}
	return out
}

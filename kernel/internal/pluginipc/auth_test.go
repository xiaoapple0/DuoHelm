package pluginipc

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	"github.com/xiaoapple0/duohelm/internal/netguard"
)

func ctxTimeout(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// rawConn 建一条不带任何鉴权拦截器的连接（经 netguard 拨号），用来手工构造缺失/错误/重复的 authorization。
func rawConn(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient("passthrough:///"+addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(netguard.GRPCDialer("tcp")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

func callEcho(ctx context.Context, cc grpc.ClientConnInterface) error {
	_, err := echov1.NewEchoServiceClient(cc).Echo(ctx, &echov1.EchoRequest{Message: "hi"})
	return err
}

// callStream 打开双向流并发一条消息再收一条；服务端拒绝时状态码出现在 Recv 上。
func callStream(ctx context.Context, cc grpc.ClientConnInterface) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := echov1.NewEchoServiceClient(cc).EchoStream(ctx)
	if err != nil {
		return err
	}
	if err := st.Send(&echov1.EchoStreamRequest{Message: "hi"}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	_ = st.CloseSend()
	_, err = st.Recv()
	return err
}

func wantCode(t *testing.T, what string, err error, want codes.Code) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: 期望 %s，实际调用成功（未被拒绝）", what, want)
		return
	}
	if got := status.Code(err); got != want {
		t.Errorf("%s: 期望 %s，实际 %s（%v）", what, want, got, err)
	}
}

// 无 Token / 错 Token / 格式不对 / 多条 authorization 的一元与流式调用都返回 UNAUTHENTICATED，且业务 handler 一次都没执行。
func TestServerRejectsBadCredentials(t *testing.T) {
	testsandboxEnv(t)
	tok := mustToken(t)
	svc := &echoServer{}
	addr := servePlugin(t, TransportTCP, TCPListenEndpoint, tok, svc)
	other := mustToken(t).Reveal()

	cases := map[string][]string{
		"无 Token":           nil,
		"错误 Token":          {"Bearer " + other},
		"空 Bearer":          {"Bearer "},
		"缺少 Bearer 前缀":      {tok.Reveal()},
		"小写 bearer":         {"bearer " + tok.Reveal()},
		"Basic 方案":          {"Basic " + tok.Reveal()},
		"Token 后多余字符":       {"Bearer " + tok.Reveal() + "x"},
		"Token 前多余空格":       {"Bearer  " + tok.Reveal()},
		"两条（一对一错）":          {"Bearer " + tok.Reveal(), "Bearer " + other},
		"两条（一错一对）":          {"Bearer " + other, "Bearer " + tok.Reveal()},
		"两条（都对）":            {"Bearer " + tok.Reveal(), "Bearer " + tok.Reveal()},
		"Token 的前缀":         {"Bearer " + tok.Reveal()[:20]},
		"空 authorization 值": {""},
	}
	for name, vals := range cases {
		t.Run(name, func(t *testing.T) {
			cc := rawConn(t, addr)
			ctx := ctxTimeout(t)
			if len(vals) > 0 {
				pairs := make([]string, 0, 2*len(vals))
				for _, v := range vals {
					pairs = append(pairs, "authorization", v)
				}
				ctx = metadata.AppendToOutgoingContext(ctx, pairs...)
			}
			wantCode(t, "一元", callEcho(ctx, cc), codes.Unauthenticated)
			wantCode(t, "双向流", callStream(ctx, cc), codes.Unauthenticated)
		})
	}
	if n := svc.calls.Load(); n != 0 {
		t.Fatalf("鉴权失败的请求不得进入业务 handler，实际执行了 %d 次", n)
	}
}

// 正确 Token 经本包 Dial 的客户端拦截器自动附加：一元与双向流都成功，业务 handler 执行。
func TestClientInterceptorsAttachToken(t *testing.T) {
	testsandboxEnv(t)
	tok := mustToken(t)
	svc := &echoServer{}
	addr := servePlugin(t, TransportTCP, TCPListenEndpoint, tok, svc)

	cc, err := Dial(DialConfig{Transport: TransportTCP, Endpoint: addr, Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	ctx := ctxTimeout(t)
	if err := callEcho(ctx, cc); err != nil {
		t.Fatalf("一元: %v", err)
	}
	if err := callStream(ctx, cc); err != nil {
		t.Fatalf("双向流: %v", err)
	}
	if svc.calls.Load() != 2 {
		t.Fatalf("业务 handler 应执行 2 次，实际 %d", svc.calls.Load())
	}
}

// 客户端用错误 Token：被服务端拒绝；错误信息不含任何一方的 Token。
func TestWrongClientTokenRejectedWithoutLeak(t *testing.T) {
	testsandboxEnv(t)
	serverTok, clientTok := mustToken(t), mustToken(t)
	svc := &echoServer{}
	addr := servePlugin(t, TransportTCP, TCPListenEndpoint, serverTok, svc)
	cc, err := Dial(DialConfig{Transport: TransportTCP, Endpoint: addr, Token: clientTok})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	ctx := ctxTimeout(t)
	uErr, sErr := callEcho(ctx, cc), callStream(ctx, cc)
	wantCode(t, "一元", uErr, codes.Unauthenticated)
	wantCode(t, "双向流", sErr, codes.Unauthenticated)
	for _, err := range []error{uErr, sErr} {
		for _, tk := range []Token{serverTok, clientTok} {
			if err != nil && strings.Contains(err.Error(), tk.Reveal()) {
				t.Fatalf("错误信息泄露了 Token: %v", err)
			}
		}
	}
	if svc.calls.Load() != 0 {
		t.Fatal("业务 handler 不应被执行")
	}
}

// 调用方 ctx 里已带 authorization 时，客户端拦截器覆盖而不是追加（追加成两条会被服务端拒绝）。
func TestClientOverridesCallerAuthorization(t *testing.T) {
	testsandboxEnv(t)
	tok := mustToken(t)
	addr := servePlugin(t, TransportTCP, TCPListenEndpoint, tok, &echoServer{})
	cc, err := Dial(DialConfig{Transport: TransportTCP, Endpoint: addr, Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	ctx := metadata.AppendToOutgoingContext(ctxTimeout(t), "authorization", "Bearer smuggled")
	if err := callEcho(ctx, cc); err != nil {
		t.Fatalf("一元: %v", err)
	}
	if err := callStream(ctx, cc); err != nil {
		t.Fatalf("双向流: %v", err)
	}
}

// 空/零值 Token 在所有构造函数处 fail closed（ConstantTimeCompare(nil, nil) 等于 1，不能靠它兜底）。
func TestEmptyTokenFailsClosed(t *testing.T) {
	var zero Token
	if _, err := ServerUnaryInterceptor(zero); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("ServerUnaryInterceptor: %v", err)
	}
	if _, err := ServerStreamInterceptor(zero); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("ServerStreamInterceptor: %v", err)
	}
	if _, err := ClientUnaryInterceptor(zero); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("ClientUnaryInterceptor: %v", err)
	}
	if _, err := ClientStreamInterceptor(zero); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("ClientStreamInterceptor: %v", err)
	}
	if _, err := NewServer(zero); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("NewServer: %v", err)
	}
	if _, err := Dial(DialConfig{Transport: TransportTCP, Endpoint: "127.0.0.1:1"}); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("Dial: %v", err)
	}
	// tokenMatches 自身也不放过空值。
	if tokenMatches(zero, "") || tokenMatches(zero, "x") || tokenMatches(mustToken(t), "") {
		t.Error("tokenMatches 对空值必须为 false")
	}
}

func TestTokenMatches(t *testing.T) {
	tok := mustToken(t)
	if !tokenMatches(tok, tok.Reveal()) {
		t.Error("相同 Token 应匹配")
	}
	for _, got := range []string{"x", tok.Reveal() + "x", tok.Reveal()[1:], mustToken(t).Reveal()} {
		if tokenMatches(tok, got) {
			t.Errorf("不应匹配 %q", got)
		}
	}
}

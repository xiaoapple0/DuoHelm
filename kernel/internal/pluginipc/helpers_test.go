package pluginipc

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// echoServer 是测试用的业务服务：calls 统计业务 handler 被执行的次数，用来证明鉴权失败时 handler 一次都没跑。
type echoServer struct {
	echov1.UnimplementedEchoServiceServer
	calls atomic.Int64
}

func (e *echoServer) Echo(_ context.Context, r *echov1.EchoRequest) (*echov1.EchoResponse, error) {
	e.calls.Add(1)
	return &echov1.EchoResponse{Message: "echo:" + r.GetMessage()}, nil
}

func (e *echoServer) EchoStream(s grpc.BidiStreamingServer[echov1.EchoStreamRequest, echov1.EchoStreamResponse]) error {
	e.calls.Add(1)
	for {
		in, err := s.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.Send(&echov1.EchoStreamResponse{Message: "echo:" + in.GetMessage()}); err != nil {
			return err
		}
	}
}

// servePlugin 扮演插件：在 ep 上监听（经 Listen），服务端校验器使用 tok，返回实际端点。
// 测试结束时停止服务并等待 Serve 返回，不留后台协程。
func servePlugin(t *testing.T, tr Transport, ep string, tok Token, svc *echoServer) string {
	t.Helper()
	l, err := Listen(tr, ep)
	if err != nil {
		t.Fatalf("Listen(%s, %s): %v", tr, ep, err)
	}
	srv, err := NewServer(tok)
	if err != nil {
		_ = l.Close()
		t.Fatalf("NewServer: %v", err)
	}
	echov1.RegisterEchoServiceServer(srv, svc)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(l)
	}()
	t.Cleanup(func() {
		srv.Stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("gRPC 服务端没有在 10s 内退出")
		}
	})
	return l.Addr().String()
}

// newTestSession 在沙箱里创建会话，并在测试结束时清理私有目录。
func newTestSession(t *testing.T, tr Transport) *Session {
	t.Helper()
	sb := testsandbox.New(t)
	s, err := NewSession(tr, sb.Tmp)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Session.Close: %v", err)
		}
	})
	return s
}

func mustToken(t *testing.T) Token {
	t.Helper()
	tok, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// canary 是一个只用来“被连接就报警”的回环监听：证明被拒绝的端点从未被拨号。
type canary struct {
	addr  string
	conns atomic.Int64
	done  chan struct{}
}

func newCanary(t *testing.T) *canary {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &canary{addr: l.Addr().String(), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			c.conns.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-c.done
	})
	return c
}

// testsandboxEnv 只为需要隔离环境变量与临时目录的测试创建沙箱。
func testsandboxEnv(t *testing.T) {
	t.Helper()
	testsandbox.New(t)
}

// testsandboxTmp 创建沙箱并返回其临时目录。
func testsandboxTmp(t *testing.T) string {
	t.Helper()
	return testsandbox.New(t).Tmp
}

// newPlainClient 建一个不带鉴权、经 netguard 拨号的客户端，target 由调用方决定（只用于前提自检）。
func newPlainClient(target string) (*grpc.ClientConn, error) {
	return grpc.NewClient(target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(netguard.GRPCDialer("tcp")))
}

// shortBase 返回足够短的系统临时目录，必须在 testsandbox.New 之前调用：沙箱会把临时目录重定向到很长的 t.TempDir 路径，
// 在 Windows 与 macOS 上会让 UDS 路径超限。测试只在其下创建并清理自己的子目录。
func shortBase(t *testing.T) string {
	t.Helper()
	return os.TempDir()
}

// newTestUDSSession 创建 UDS 会话（基目录取沙箱之前的系统临时目录）。
func newTestUDSSession(t *testing.T) *Session {
	t.Helper()
	base := shortBase(t)
	testsandbox.New(t)
	s, err := NewSession(TransportUDS, base)
	if err != nil {
		t.Fatalf("NewSession(uds): %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Session.Close: %v", err)
		}
	})
	return s
}

// testsandboxSession 建立零污染沙箱并返回其临时目录。
func testsandboxSession(t *testing.T) string {
	t.Helper()
	return testsandbox.New(t).Tmp
}

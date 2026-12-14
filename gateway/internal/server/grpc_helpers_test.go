package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/test/bufconn"

	"github.com/xiaoapple0/duohelm/gateway/internal/auth"
	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

// countingBackend 记录后端被取连接的次数，用来证明被拒绝的调用从未触达后端。
type countingBackend struct {
	Backend
	conns atomic.Int32
}

func (b *countingBackend) Conn(ctx context.Context) (grpc.ClientConnInterface, error) {
	b.conns.Add(1)
	return b.Backend.Conn(ctx)
}

// gw 是一套真实 mTLS gRPC 服务端（bufconn 上）：真实 state.Store、guard、Safety、配对会话与进程内回声后端，时钟为假时钟。
// syncBuffer 是并发安全的日志缓冲。
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type gw struct {
	*rig
	logs    *syncBuffer
	id      state.Identity
	pairing *auth.Pairing
	backend *countingBackend
	srv     *Server
	lis     *bufconn.Listener
}

func newGW(t *testing.T, backendOverride func(Backend) Backend) *gw {
	t.Helper()
	r := newRig(t)
	id, err := r.st.LoadOrCreateIdentity(state.DefaultCommonName, nil)
	if err != nil {
		t.Fatal(err)
	}
	pairing, err := auth.NewPairing(auth.PairingConfig{ServerFingerprint: id.Fingerprint, CACertPEM: id.CACertPEM, Peers: r.st, Clock: r.clock})
	if err != nil {
		t.Fatal(err)
	}
	eb := NewEchoBackend()
	t.Cleanup(eb.Close)
	var inner Backend = eb
	if backendOverride != nil {
		inner = backendOverride(eb)
	}
	cb := &countingBackend{Backend: inner}
	tlsCfg, err := auth.NewServerTLSConfig(id.Certificate, r.st, pairing)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	srv, err := NewServer(ServerConfig{
		Safety: r.s, Pairing: pairing, Peers: r.st, Backend: cb, TLS: tlsCfg,
		GatewayID: id.GatewayID, Version: "test", Clock: r.clock,
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	lis := bufconn.Listen(1 << 20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(lis)
	}()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
		<-done
	})
	return &gw{logs: logs, rig: r, id: id, pairing: pairing, backend: cb, srv: srv, lis: lis}
}

// kernelCert 生成一份内核客户端身份。
func kernelCert(t *testing.T) tls.Certificate {
	t.Helper()
	id, err := gwcrypto.GenerateIdentity("test-kernel", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := id.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// pair 把 cert 直接写入已配对白名单（跳过配对码流程，配对流程有专门的用例）。
func (g *gw) pair(t *testing.T, cert tls.Certificate) {
	t.Helper()
	k := state.PairedKernel{Fingerprint: gwcrypto.CertFingerprintSHA256(cert.Leaf), KernelID: "test-kernel", PairedAtNs: 1}
	if err := g.st.AddPeer(k); err != nil {
		t.Fatal(err)
	}
}

// client 是一个连到网关的内核侧客户端，三个契约共用同一条连接。
type client struct {
	cc      *grpc.ClientConn
	Control gatewayv1.GatewayControlServiceClient
	Echo    echov1.EchoServiceClient
	Plugin  pluginv1.PluginLifecycleClient
}

func (g *gw) dial(t *testing.T, tlsCfg *tls.Config) *client {
	t.Helper()
	cc, err := grpc.NewClient("passthrough:///gateway",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return g.lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return &client{
		cc: cc, Control: gatewayv1.NewGatewayControlServiceClient(cc),
		Echo: echov1.NewEchoServiceClient(cc), Plugin: pluginv1.NewPluginLifecycleClient(cc),
	}
}

// kernel 以 cert 为身份、固定网关指纹连接。
func (g *gw) kernel(t *testing.T, cert tls.Certificate) *client {
	t.Helper()
	cfg, err := gwcrypto.NewPinnedClientTLSConfig(cert, g.id.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	return g.dial(t, cfg)
}

// anon 不出示客户端证书、只固定服务端指纹（仅测试用：生产代码没有这种客户端模式）。
func (g *gw) anon(t *testing.T) *client {
	t.Helper()
	want := g.id.Fingerprint
	return g.dial(t, &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, //nolint:gosec // 测试客户端：由 VerifyConnection 按指纹固定服务端
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || gwcrypto.CertFingerprintSHA256(cs.PeerCertificates[0]) != want {
				return errors.New("测试客户端：服务端指纹不符")
			}
			return nil
		},
	})
}

func rpcCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// sync 用新 nonce 同步内核急停状态。
func (c *client) sync(t *testing.T, halted bool) *gatewayv1.SyncSafetyStateResponse {
	t.Helper()
	resp, err := c.Control.SyncSafetyState(rpcCtx(t), &gatewayv1.SyncSafetyStateRequest{Halted: halted, ReconcileNonce: "n-1"})
	if err != nil {
		t.Fatalf("SyncSafetyState: %v", err)
	}
	return resp
}

// echo 发一次 Echo，返回错误。
func (c *client) echo(t *testing.T, msg string) (*echov1.EchoResponse, error) {
	t.Helper()
	return c.Echo.Echo(rpcCtx(t), &echov1.EchoRequest{Message: msg})
}

// hb 是一条已建立的心跳流。
type hb struct {
	t      *testing.T
	stream grpc.BidiStreamingClient[gatewayv1.HeartbeatPing, gatewayv1.HeartbeatPong]
	cancel context.CancelFunc
	seq    uint64
}

// openHeartbeat 建立心跳流并完成一次 ping/pong，确保网关一侧已登记这条流再返回。
func (c *client) openHeartbeat(t *testing.T) *hb {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream, err := c.Control.Heartbeat(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := &hb{t: t, stream: stream, cancel: cancel}
	if _, err := h.ping(); err != nil {
		t.Fatalf("首次心跳: %v", err)
	}
	return h
}

// ping 发送下一条心跳并等待 Pong。
func (h *hb) ping() (*gatewayv1.HeartbeatPong, error) {
	h.t.Helper()
	h.seq++
	return h.pingSeq(h.seq)
}

func (h *hb) pingSeq(seq uint64) (*gatewayv1.HeartbeatPong, error) {
	h.t.Helper()
	if err := h.stream.Send(&gatewayv1.HeartbeatPing{Seq: seq, SentAtNs: 42}); err != nil {
		// 服务端已结束流时 Send 返回 io.EOF，真实状态在 Recv 里。
		_, rerr := h.stream.Recv()
		return nil, rerr
	}
	return h.stream.Recv()
}

// eventually 在 5 秒内轮询 cond（只用于等待异步的服务端状态变化，不依赖时间推进）。
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等待超时: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

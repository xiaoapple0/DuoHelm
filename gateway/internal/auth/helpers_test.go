package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/test/bufconn"

	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// fakeClock 是可手动推进的假时钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// failingStore 在 fail 为 true 时让 AddPeer 失败，用来构造白名单落盘失败。
type failingStore struct {
	PeerStore
	fail atomic.Bool
}

func (f *failingStore) AddPeer(p state.PairedKernel) error {
	if f.fail.Load() {
		return errors.New("磁盘已满")
	}
	return f.PeerStore.AddPeer(p)
}

// env 是一个带真实 state.Store、配对会话与假时钟的网关认证环境。
type env struct {
	store   *state.Store
	peers   *failingStore
	id      state.Identity
	clock   *fakeClock
	pairing *Pairing
}

func newEnv(t *testing.T, mutate ...func(*PairingConfig)) *env {
	t.Helper()
	sb := testsandbox.New(t)
	st, err := state.Open(filepath.Join(sb.Root, "gw"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.LoadOrCreateIdentity(state.DefaultCommonName, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{store: st, peers: &failingStore{PeerStore: st}, id: id, clock: newClock()}
	cfg := PairingConfig{ServerFingerprint: id.Fingerprint, CACertPEM: id.CACertPEM, Peers: e.peers, Clock: e.clock}
	for _, m := range mutate {
		m(&cfg)
	}
	e.pairing, err = NewPairing(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// newClientCert 生成一份内核客户端身份。
func newClientCert(t *testing.T) tls.Certificate {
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

// peerOf 构造“握手里出示了该证书”的 PeerAuth。
func peerOf(cert tls.Certificate) gwcrypto.PeerAuth {
	leaf := cert.Leaf
	return gwcrypto.PeerAuth{Presented: true, Certificate: leaf, Fingerprint: gwcrypto.CertFingerprintSHA256(leaf)}
}

func fpOf(cert tls.Certificate) string { return gwcrypto.CertFingerprintSHA256(cert.Leaf) }

// issue 创建配对码并返回明文。
func (e *env) issue(t *testing.T) string {
	t.Helper()
	iss, err := e.pairing.CreatePairingCode(0)
	if err != nil {
		t.Fatal(err)
	}
	return iss.Code.Reveal()
}

// fakeGateway 是只实现认证相关方法的 GatewayControlService：Pair 走真实的 Pairing，其余返回固定内容。
type fakeGateway struct {
	gatewayv1.UnimplementedGatewayControlServiceServer
	pairing   *Pairing
	id        state.Identity
	pairCalls atomic.Int32
	seenPeers chan bool // 记录各调用里 PeerFromContext 的 Paired 值
}

func (f *fakeGateway) Pair(ctx context.Context, req *gatewayv1.PairRequest) (*gatewayv1.PairResponse, error) {
	f.pairCalls.Add(1)
	res, err := f.pairing.Pair(req.GetPairingCode(), req.GetKernelId(), PeerFromContext(ctx))
	if err != nil {
		return nil, StatusError(err)
	}
	return &gatewayv1.PairResponse{GatewayId: res.GatewayID, ServerCertFingerprint: res.ServerFingerprint, CaCertPem: res.CACertPEM}, nil
}

func (f *fakeGateway) GetGatewayStatus(ctx context.Context, _ *gatewayv1.GetGatewayStatusRequest) (*gatewayv1.GetGatewayStatusResponse, error) {
	select {
	case f.seenPeers <- PeerFromContext(ctx).Paired:
	default:
	}
	return &gatewayv1.GetGatewayStatusResponse{GatewayId: f.id.GatewayID}, nil
}

func (f *fakeGateway) Heartbeat(stream grpc.BidiStreamingServer[gatewayv1.HeartbeatPing, gatewayv1.HeartbeatPong]) error {
	select {
	case f.seenPeers <- PeerFromContext(stream.Context()).Paired:
	default:
	}
	if _, err := stream.Recv(); err != nil {
		return err
	}
	return stream.Send(&gatewayv1.HeartbeatPong{})
}

// server 是 bufconn 上的真实 mTLS gRPC 服务端，装好了认证拦截器。
type server struct {
	gw  *fakeGateway
	lis *bufconn.Listener
	env *env
}

func (e *env) startServer(t *testing.T, allowed func() []string) *server {
	t.Helper()
	tlsCfg, err := NewServerTLSConfig(e.id.Certificate, e.peers, e.pairing)
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.UnaryInterceptor(UnaryServerInterceptor(allowed)),
		grpc.StreamInterceptor(StreamServerInterceptor(allowed)),
	)
	gw := &fakeGateway{pairing: e.pairing, id: e.id, seenPeers: make(chan bool, 16)}
	gatewayv1.RegisterGatewayControlServiceServer(gs, gw)
	lis := bufconn.Listen(1 << 20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = gs.Serve(lis)
	}()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
		<-done
	})
	return &server{gw: gw, lis: lis, env: e}
}

// dial 用 clientTLS 连接服务端（懒连接，首个 RPC 时才握手）。
func (s *server) dial(t *testing.T, clientTLS *tls.Config) gatewayv1.GatewayControlServiceClient {
	t.Helper()
	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return s.lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(credentials.NewTLS(clientTLS)),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return gatewayv1.NewGatewayControlServiceClient(cc)
}

// pinnedTLS 是出示 cert、固定服务端指纹的客户端配置。
func (s *server) pinnedTLS(t *testing.T, cert tls.Certificate) *tls.Config {
	t.Helper()
	cfg, err := gwcrypto.NewPinnedClientTLSConfig(cert, s.env.id.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// anonTLS 是不出示客户端证书、只固定服务端指纹的客户端配置（仅供测试：生产代码没有这种模式）。
func (s *server) anonTLS() *tls.Config {
	want := s.env.id.Fingerprint
	verify := func(certs []*x509.Certificate) error {
		if len(certs) == 0 || gwcrypto.CertFingerprintSHA256(certs[0]) != want {
			return errors.New("测试客户端：服务端指纹不符")
		}
		return nil
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, //nolint:gosec // 测试客户端：由下面两个回调按指纹固定服务端
		VerifyConnection:   func(cs tls.ConnectionState) error { return verify(cs.PeerCertificates) },
	}
}

func rpcCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// pairedKernel 把证书包装成白名单条目。
func pairedKernel(cert tls.Certificate) state.PairedKernel {
	return state.PairedKernel{Fingerprint: fpOf(cert), KernelID: "test-kernel", PairedAtNs: 1}
}

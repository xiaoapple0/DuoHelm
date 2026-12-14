package gatewayclient

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

// 内核测试不能导入 gateway/internal/...（Go internal 规则：它只对 gateway/ 下的代码可见），所以这里用最小的假网关：
// 真实的 mTLS 监听（与网关同一份 gwcrypto 服务端配置，含“配对期间可选客户端证书”模式）+ 真实的 gRPC 服务，
// 只实现本包用到的 Pair 与 GetGatewayStatus，并带计数器，用来证明“被拒绝的连接没有走到网关”。

// countingListener 统计被接受的连接数：被 egress 或客户端拒绝的连接不会走到 Accept。
type countingListener struct {
	net.Listener
	accepted atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return c, err
}

func countingListen(t *testing.T) *countingListener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cl := &countingListener{Listener: ln}
	t.Cleanup(func() { _ = ln.Close() })
	return cl
}

type fakeGW struct {
	gatewayv1.UnimplementedGatewayControlServiceServer

	ln   *countingListener
	addr string
	id   gwcrypto.Identity
	cert tls.Certificate

	mu            sync.Mutex
	allowed       []string // 已配对内核的客户端指纹
	pairingActive bool
	code          gwcrypto.PairingCode

	// 可注入的异常响应。
	respGatewayID   string // 非空则覆盖 Pair 与 GetGatewayStatus 里的 gateway_id
	respFingerprint string // 非空则覆盖 Pair 响应里的 server_cert_fingerprint

	pairCalls   atomic.Int32
	statusCalls atomic.Int32
	pairedFPs   []string
}

// newFakeGW 启动假网关。codeFor 决定配对码内嵌哪个服务端指纹：nil 表示内嵌网关自己的指纹；
// 非 nil 时（如冒名场景）内嵌它返回的指纹。
func newFakeGW(t *testing.T, e *env, codeFor func(self string) string) *fakeGW {
	t.Helper()
	id, err := gwcrypto.GenerateIdentity("fake-gateway", 0, e.clk)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := id.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	g := &fakeGW{ln: countingListen(t), id: id, cert: cert}
	g.addr = g.ln.Addr().String()
	embed := id.Fingerprint
	if codeFor != nil {
		embed = codeFor(id.Fingerprint)
	}
	g.code, err = gwcrypto.GeneratePairingCode(embed)
	if err != nil {
		t.Fatal(err)
	}
	g.pairingActive = true

	cfg, err := gwcrypto.NewPinnedServerTLSConfig(cert, g.allowedFPs,
		gwcrypto.AllowNoClientCert(), gwcrypto.WithPairingSession(g.active), gwcrypto.WithClock(e.clk))
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(cfg)))
	gatewayv1.RegisterGatewayControlServiceServer(srv, g)
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(g.ln) }()
	t.Cleanup(func() { srv.Stop(); <-done })
	return g
}

func (g *fakeGW) allowedFPs() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.allowed...)
}

func (g *fakeGW) active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pairingActive
}

func (g *fakeGW) gatewayID() string {
	if g.respGatewayID != "" {
		return g.respGatewayID
	}
	return g.id.Fingerprint[:GatewayIDLen]
}

func (g *fakeGW) codeString() string { return g.code.Reveal() }

func peerAuth(ctx context.Context, allowed func() []string) gwcrypto.PeerAuth {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return gwcrypto.PeerAuth{}
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return gwcrypto.PeerAuth{}
	}
	return gwcrypto.ClientAuthFromState(info.State, allowed)
}

func (g *fakeGW) Pair(ctx context.Context, req *gatewayv1.PairRequest) (*gatewayv1.PairResponse, error) {
	g.pairCalls.Add(1)
	pa := peerAuth(ctx, g.allowedFPs)
	if !pa.Presented {
		return nil, status.Error(codes.Unauthenticated, "no client cert")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.pairingActive || !gwcrypto.VerifyPairingCode(g.code, req.GetPairingCode()) {
		return nil, status.Error(codes.PermissionDenied, "denied")
	}
	g.allowed = append(g.allowed, pa.Fingerprint)
	g.pairedFPs = append(g.pairedFPs, pa.Fingerprint)
	g.pairingActive = false
	fp := g.id.Fingerprint
	if g.respFingerprint != "" {
		fp = g.respFingerprint
	}
	return &gatewayv1.PairResponse{GatewayId: g.gatewayID(), ServerCertFingerprint: fp, CaCertPem: string(g.id.CACertPEM)}, nil
}

func (g *fakeGW) GetGatewayStatus(ctx context.Context, _ *gatewayv1.GetGatewayStatusRequest) (*gatewayv1.GetGatewayStatusResponse, error) {
	g.statusCalls.Add(1)
	if pa := peerAuth(ctx, g.allowedFPs); !pa.Paired {
		return nil, status.Error(codes.Unauthenticated, "not paired")
	}
	return &gatewayv1.GetGatewayStatusResponse{GatewayId: g.gatewayID(), Version: "test"}, nil
}

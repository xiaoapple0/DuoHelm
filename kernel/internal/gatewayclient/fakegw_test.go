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
	refuse   atomic.Bool // 为 true 时接受后立即关闭新连接（模拟网络不可达 / 网关重启中）

	mu    sync.Mutex
	conns []net.Conn
}

func (l *countingListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.accepted.Add(1)
		if l.refuse.Load() {
			_ = c.Close()
			continue
		}
		l.mu.Lock()
		l.conns = append(l.conns, c)
		l.mu.Unlock()
		return c, nil
	}
}

// dropAll 关闭全部已接受的连接（模拟断网 / 连接被重置）。
func (l *countingListener) dropAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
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

	// 心跳与同步（G3a-2）。gen 是当前心跳流的代号，0 表示没有存活的心跳流；synced 表示该流上已完成同步。
	hbGen      int
	hbOpened   int
	synced     bool
	halted     bool   // 最近一次同步过来的 halted
	syncHalted []bool // 每次 SyncSafetyState 收到的 halted，按序
	syncCalls  int
	pings      []uint64

	muteHB       atomic.Bool   // 为 true 时收到 Ping 不回 Pong（模拟网络静默丢包）
	pongIsolated atomic.Bool   // 为 true 时 Pong 谎报 isolated=true
	syncFail     atomic.Bool   // 为 true 时 SyncSafetyState 返回错误
	syncBadNonce atomic.Bool   // 为 true 时响应的 nonce 与请求不一致
	syncIsolated atomic.Bool   // 为 true 时同步响应仍报 isolated=true
	syncFlipHalt atomic.Bool   // 为 true 时同步响应确认的 halted 与请求相反（模拟网关没有采纳所发的急停状态）
	syncHold     chan struct{} // 非 nil 时 SyncSafetyState 阻塞到它被关闭
	pongSeqSkew  atomic.Uint64 // 加到 Pong 的 seq 上（模拟协议违规）
}

func (g *fakeGW) pingSeqs() []uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]uint64(nil), g.pings...)
}

func (g *fakeGW) syncCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.syncCalls
}

func (g *fakeGW) liveStream() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hbGen != 0
}

func (g *fakeGW) hbOpenedCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hbOpened
}

func (g *fakeGW) syncHaltedValues() []bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]bool(nil), g.syncHalted...)
}

func (g *fakeGW) safetyLocked() *gatewayv1.SafetyState {
	return &gatewayv1.SafetyState{Isolated: g.hbGen == 0 || !g.synced || g.pongIsolated.Load(), Halted: g.halted}
}

func (g *fakeGW) Heartbeat(stream grpc.BidiStreamingServer[gatewayv1.HeartbeatPing, gatewayv1.HeartbeatPong]) error {
	if pa := peerAuth(stream.Context(), g.allowedFPs); !pa.Paired {
		return status.Error(codes.Unauthenticated, "not paired")
	}
	g.mu.Lock()
	g.hbOpened++
	g.hbGen = g.hbOpened
	g.synced = false
	me := g.hbGen
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		if g.hbGen == me {
			g.hbGen, g.synced = 0, false
		}
		g.mu.Unlock()
	}()
	for {
		p, err := stream.Recv()
		if err != nil {
			return err
		}
		g.mu.Lock()
		g.pings = append(g.pings, p.GetSeq())
		g.mu.Unlock()
		if g.muteHB.Load() {
			continue
		}
		g.mu.Lock()
		st := g.safetyLocked()
		g.mu.Unlock()
		if err := stream.Send(&gatewayv1.HeartbeatPong{Seq: p.GetSeq() + g.pongSeqSkew.Load(), PingSentAtNs: p.GetSentAtNs(), State: st}); err != nil {
			return err
		}
	}
}

func (g *fakeGW) SyncSafetyState(ctx context.Context, req *gatewayv1.SyncSafetyStateRequest) (*gatewayv1.SyncSafetyStateResponse, error) {
	if pa := peerAuth(ctx, g.allowedFPs); !pa.Paired {
		return nil, status.Error(codes.Unauthenticated, "not paired")
	}
	g.mu.Lock()
	g.syncCalls++
	g.syncHalted = append(g.syncHalted, req.GetHalted())
	hold := g.syncHold
	g.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	if g.syncFail.Load() {
		return nil, status.Error(codes.Internal, "sync failed")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.halted = req.GetHalted()
	if g.hbGen != 0 {
		g.synced = true
	}
	st := g.safetyLocked()
	if g.syncIsolated.Load() {
		st.Isolated = true
	}
	if g.syncFlipHalt.Load() {
		st.Halted = !st.Halted
	}
	nonce := req.GetReconcileNonce()
	if g.syncBadNonce.Load() {
		nonce = "wrong"
	}
	return &gatewayv1.SyncSafetyStateResponse{ReconcileNonce: nonce, State: st}, nil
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

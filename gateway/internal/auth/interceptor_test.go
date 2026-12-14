package auth

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("状态码 = %v（%v），期望 %v", got, err, want)
	}
}

func heartbeat(ctx context.Context, c gatewayv1.GatewayControlServiceClient) error {
	stream, err := c.Heartbeat(ctx)
	if err != nil {
		return err
	}
	if err := stream.Send(&gatewayv1.HeartbeatPing{Seq: 1}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	_, err = stream.Recv()
	return err
}

// 验收：未配对（未出示证书）的连接调用非 Pair 方法被拒，一元与流式都是 Unauthenticated，处理器从未被调用。
func TestUnpairedConnectionCannotCallNonPairMethods(t *testing.T) {
	e := newEnv(t)
	s := e.startServer(t, e.store.Fingerprints)
	c := s.dial(t, s.anonTLS())
	ctx := rpcCtx(t)

	_, err := c.GetGatewayStatus(ctx, &gatewayv1.GetGatewayStatusRequest{})
	wantCode(t, err, codes.Unauthenticated)
	wantCode(t, heartbeat(ctx, c), codes.Unauthenticated)
	_, err = c.SyncSafetyState(ctx, &gatewayv1.SyncSafetyStateRequest{})
	wantCode(t, err, codes.Unauthenticated)
	select {
	case v := <-s.gw.seenPeers:
		t.Fatalf("被拒绝的调用不得进入处理器（Paired=%v）", v)
	default:
	}

	// 没有证书时 Pair 能到达处理器，但因握手中没有客户端证书返回 Unauthenticated，且不消耗配对码。
	code := e.issue(t)
	_, err = c.Pair(ctx, &gatewayv1.PairRequest{PairingCode: code, KernelId: "k"})
	wantCode(t, err, codes.Unauthenticated)
	if s.gw.pairCalls.Load() != 1 || !e.pairing.Active() || len(e.store.Fingerprints()) != 0 {
		t.Errorf("Pair 应到达处理器一次且不消耗会话: calls=%d", s.gw.pairCalls.Load())
	}
}

// nil 白名单函数：任何连接都不算已配对，只剩 Pair 可调。
func TestNilAllowListRejectsEverythingExceptPair(t *testing.T) {
	e := newEnv(t)
	cert := newClientCert(t)
	if err := e.store.AddPeer(pairedKernel(cert)); err != nil {
		t.Fatal(err)
	}
	s := e.startServer(t, nil)
	c := s.dial(t, s.pinnedTLS(t, cert))
	_, err := c.GetGatewayStatus(rpcCtx(t), &gatewayv1.GetGatewayStatusRequest{})
	wantCode(t, err, codes.Unauthenticated)
}

// 验收：完整配对流程；配对前后同一份客户端证书的权限变化；重用旧码被拒；已配对内核可调用所有方法。
func TestPairingFlowOverMTLS(t *testing.T) {
	e := newEnv(t)
	s := e.startServer(t, e.store.Fingerprints)
	cert := newClientCert(t)
	c := s.dial(t, s.pinnedTLS(t, cert))
	ctx := rpcCtx(t)

	// 配对会话期间：待配对证书能完成握手，但只能调用 Pair。
	code := e.issue(t)
	_, err := c.GetGatewayStatus(ctx, &gatewayv1.GetGatewayStatusRequest{})
	wantCode(t, err, codes.Unauthenticated)

	resp, err := c.Pair(ctx, &gatewayv1.PairRequest{PairingCode: code, KernelId: "kernel-1"})
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if resp.GetGatewayId() != e.id.GatewayID || resp.GetServerCertFingerprint() != e.id.Fingerprint || resp.GetCaCertPem() != string(e.id.CACertPEM) {
		t.Errorf("PairResponse = %v", resp)
	}
	if got := e.store.Fingerprints(); !slices.Equal(got, []string{fpOf(cert)}) {
		t.Fatalf("白名单应是握手里出示的证书指纹: %v", got)
	}

	// 配对后：同一证书的新连接是已配对内核，可调用其他方法与流。
	paired := s.dial(t, s.pinnedTLS(t, cert))
	st, err := paired.GetGatewayStatus(ctx, &gatewayv1.GetGatewayStatusRequest{})
	if err != nil || st.GetGatewayId() != e.id.GatewayID {
		t.Fatalf("已配对内核应能调用 GetGatewayStatus: %v %v", st, err)
	}
	if err := heartbeat(ctx, paired); err != nil {
		t.Errorf("已配对内核应能建立心跳流: %v", err)
	}
	for range 2 {
		select {
		case v := <-s.gw.seenPeers:
			if !v {
				t.Error("处理器里的 PeerFromContext 应报告 Paired=true")
			}
		default:
			t.Error("处理器应记录到一次调用")
		}
	}

	// 重用旧码：已配对的内核再次 Pair 被拒（会话已销毁），不会新增白名单。
	_, err = paired.Pair(ctx, &gatewayv1.PairRequest{PairingCode: code, KernelId: "kernel-1"})
	wantCode(t, err, codes.PermissionDenied)
	// 另一份新证书（没有会话也不在白名单）在 TLS 层就被拒绝，Pair 处理器根本不会被调用。
	calls := s.gw.pairCalls.Load()
	intruder := s.dial(t, s.pinnedTLS(t, newClientCert(t)))
	_, err = intruder.Pair(ctx, &gatewayv1.PairRequest{PairingCode: code, KernelId: "evil"})
	wantCode(t, err, codes.Unavailable)
	if s.gw.pairCalls.Load() != calls || len(e.store.Fingerprints()) != 1 {
		t.Error("TLS 层被拒绝的连接不得到达 Pair 处理器或改变白名单")
	}
}

// 验收：非法指纹客户端（不在白名单且没有有效配对会话）被 TLS 层拒绝，RPC 根本到不了处理器。
func TestUnlistedClientCertRejectedByTLS(t *testing.T) {
	e := newEnv(t)
	cert := newClientCert(t)
	if err := e.store.AddPeer(pairedKernel(cert)); err != nil {
		t.Fatal(err)
	}
	s := e.startServer(t, e.store.Fingerprints)
	ctx := rpcCtx(t)

	// 白名单内的证书正常。
	if _, err := s.dial(t, s.pinnedTLS(t, cert)).GetGatewayStatus(ctx, &gatewayv1.GetGatewayStatusRequest{}); err != nil {
		t.Fatalf("白名单内的证书应能调用: %v", err)
	}
	<-s.gw.seenPeers
	// 白名单外的证书：无会话时 TLS 拒绝。
	stranger := s.dial(t, s.pinnedTLS(t, newClientCert(t)))
	_, err := stranger.GetGatewayStatus(ctx, &gatewayv1.GetGatewayStatusRequest{})
	wantCode(t, err, codes.Unavailable)
	_, err = stranger.Pair(ctx, &gatewayv1.PairRequest{PairingCode: "x", KernelId: "k"})
	wantCode(t, err, codes.Unavailable)
	if s.gw.pairCalls.Load() != 0 || len(s.gw.seenPeers) != 0 {
		t.Error("被 TLS 拒绝的连接不得到达任何处理器")
	}
}

// 握手层面的直接断言：服务端 Handshake 返回指纹不匹配错误，而不是只靠 gRPC 的错误码推断。
func TestServerHandshakeRejectsUnlistedFingerprint(t *testing.T) {
	e := newEnv(t)
	cfg, err := NewServerTLSConfig(e.id.Certificate, e.peers, e.pairing)
	if err != nil {
		t.Fatal(err)
	}
	handshake := func(clientCert tls.Certificate) error { return serverHandshake(t, cfg, e.id.Fingerprint, clientCert) }
	cert := newClientCert(t)
	if err := handshake(cert); !errors.Is(err, gwcrypto.ErrFingerprintMismatch) {
		t.Errorf("无会话且不在白名单：期望指纹不匹配，得到 %v", err)
	}
	e.issue(t)
	if err := handshake(cert); err != nil {
		t.Errorf("配对会话期间待配对证书应能完成握手: %v", err)
	}
	e.pairing.Cancel()
	if err := handshake(cert); !errors.Is(err, gwcrypto.ErrFingerprintMismatch) {
		t.Errorf("会话作废后应再次被拒: %v", err)
	}
	if err := e.store.AddPeer(pairedKernel(cert)); err != nil {
		t.Fatal(err)
	}
	if err := handshake(cert); err != nil {
		t.Errorf("加入白名单后应能握手: %v", err)
	}
}

// serverHandshake 在内存管道上让 cfg 作服务端、出示 clientCert 的固定指纹客户端作对端，返回服务端的握手错误。
func serverHandshake(t *testing.T, cfg *tls.Config, serverFingerprint string, clientCert tls.Certificate) error {
	t.Helper()
	cc, sc := net.Pipe()
	defer func() { _ = cc.Close(); _ = sc.Close() }()
	_ = cc.SetDeadline(time.Now().Add(10 * time.Second))
	_ = sc.SetDeadline(time.Now().Add(10 * time.Second))
	clientCfg, err := gwcrypto.NewPinnedClientTLSConfig(clientCert, serverFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		c := tls.Client(cc, clientCfg)
		err := c.Handshake()
		if err == nil { // TLS 1.3：客户端握手先于服务端校验客户端证书完成，拒绝以后续读取的 alert 体现
			_, err = c.Read(make([]byte, 1))
		}
		done <- err
	}()
	srvErr := tls.Server(sc, cfg).Handshake()
	_ = sc.Close()
	if cliErr := <-done; srvErr != nil && cliErr == nil {
		t.Error("服务端拒绝时客户端不应读到正常数据")
	}
	return srvErr
}

// 调用方经 opts 误传 WithPairingSession 不得覆盖绑定到 Pairing.Active 的会话回调：否则无会话时未列名证书也能完成握手。
func TestNewServerTLSConfigOptsCannotOverrideSessionBinding(t *testing.T) {
	e := newEnv(t)
	cfg, err := NewServerTLSConfig(e.id.Certificate, e.peers, e.pairing, gwcrypto.WithPairingSession(func() bool { return true }))
	if err != nil {
		t.Fatal(err)
	}
	if err := serverHandshake(t, cfg, e.id.Fingerprint, newClientCert(t)); !errors.Is(err, gwcrypto.ErrFingerprintMismatch) {
		t.Errorf("无配对会话时未列名证书必须被拒，opts 不得覆盖会话回调: %v", err)
	}
}

// 白名单每次调用实时读取：unpair 之后，已建立的长连接在下一次调用起失去权限。
func TestUnpairRevokesEstablishedConnection(t *testing.T) {
	e := newEnv(t)
	cert := newClientCert(t)
	if err := e.store.AddPeer(pairedKernel(cert)); err != nil {
		t.Fatal(err)
	}
	s := e.startServer(t, e.store.Fingerprints)
	c := s.dial(t, s.pinnedTLS(t, cert))
	ctx := rpcCtx(t)
	if _, err := c.GetGatewayStatus(ctx, &gatewayv1.GetGatewayStatusRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.ClearPeers(); err != nil {
		t.Fatal(err)
	}
	_, err := c.GetGatewayStatus(ctx, &gatewayv1.GetGatewayStatusRequest{})
	if code := status.Code(err); code != codes.Unauthenticated && code != codes.Unavailable {
		t.Errorf("unpair 后的下一次调用必须被拒绝: %v", err)
	}
}

func TestStatusErrorMapping(t *testing.T) {
	cases := []struct {
		err  error
		want codes.Code
	}{
		{nil, codes.OK},
		{ErrNoClientCert, codes.Unauthenticated},
		{ErrInvalidArgument, codes.InvalidArgument},
		{&DeniedError{Reason: ReasonExpired}, codes.PermissionDenied},
		{ErrAlreadyPaired, codes.FailedPrecondition},
		{ErrPersist, codes.Internal},
		{errors.New("磁盘已满 /secret/path"), codes.Internal},
	}
	for _, c := range cases {
		err := StatusError(c.err)
		if got := status.Code(err); got != c.want {
			t.Errorf("%v → %v，期望 %v", c.err, got, c.want)
		}
		if c.err != nil && (err.Error() == c.err.Error() && c.want == codes.Internal) {
			t.Errorf("Internal 错误不得回显底层错误文本: %v", err)
		}
	}
}

func TestPeerFromContextZeroValueWithoutInterceptor(t *testing.T) {
	if pa := PeerFromContext(context.Background()); pa.Presented || pa.Paired || pa.Certificate != nil {
		t.Errorf("没有经过拦截器的 ctx 必须是零值身份: %+v", pa)
	}
}

func TestNewServerTLSConfigRequiresDependencies(t *testing.T) {
	e := newEnv(t)
	if _, err := NewServerTLSConfig(e.id.Certificate, nil, e.pairing); err == nil {
		t.Error("peers 为 nil 应被拒绝")
	}
	if _, err := NewServerTLSConfig(e.id.Certificate, e.peers, nil); err == nil {
		t.Error("pairing 为 nil 应被拒绝")
	}
}

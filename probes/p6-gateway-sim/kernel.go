package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

// 本文件是探针自带的“假内核”：真实 duohelm daemon 不提供经网关调用 Echo 的入口，而一个网关同时只配对一个内核，
// 所以场景 3、4（网关侧）、5（网关侧）、6 里“以内核身份调用网关托管的 sim-echo”由探针自己扮演内核完成：
// 用与真实内核相同的根模块 internal/gwcrypto 与 gen/go 协议代码配对、固定服务端指纹、建立 mTLS 连接、
// 发心跳并同步安全状态。它只服务于探针，不是产品代码；真实内核一侧的行为由真实 duohelm 二进制观察。

const (
	kernelCN          = "p6-probe-kernel"
	heartbeatInterval = 2 * time.Second // 比真实内核的 5s 更密，只为缩短探针耗时；网关超时仍是默认的 15s
	rpcTimeout        = 15 * time.Second
)

// dialTLS 用给定的 TLS 配置建立到 addr 的 gRPC 连接（懒连接：第一次 RPC 时才握手）。
func dialTLS(addr string, cfg *tls.Config) (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///"+addr,
		grpc.WithTransportCredentials(credentials.NewTLS(cfg)),
		grpc.WithNoProxy(), // 不读取 HTTP_PROXY 等环境变量
	)
}

// newKernelCert 生成一个新的客户端身份。
func newKernelCert() (gwcrypto.Identity, tls.Certificate, error) {
	id, err := gwcrypto.GenerateIdentity(kernelCN, 0, nil)
	if err != nil {
		return gwcrypto.Identity{}, tls.Certificate{}, err
	}
	cert, err := id.TLSCertificate()
	return id, cert, err
}

// fakeKernel 是已与某个网关配对的假内核：持有客户端证书与固定下来的服务端指纹。
type fakeKernel struct {
	cert      tls.Certificate
	serverFP  string
	gatewayID string
}

// pairKernel 用 cert 在 addr 上以配对码 code 配对。握手阶段强制校验服务端指纹必须匹配配对码内嵌的前缀
// （fullFP 非空时必须完全一致）。返回的错误保留 gRPC 状态码，便于调用方判断拒绝原因。
func pairKernel(ctx context.Context, addr, code, fullFP string, cert tls.Certificate) (*fakeKernel, error) {
	pc, err := gwcrypto.ParsePairingCode(code)
	if err != nil {
		return nil, fmt.Errorf("解析配对码: %w", err)
	}
	cfg, err := gwcrypto.NewPairingClientTLSConfig(cert, pc, fullFP)
	if err != nil {
		return nil, fmt.Errorf("构造配对 TLS 配置: %w", err)
	}
	conn, err := dialTLS(addr, cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	var pr peer.Peer
	resp, err := gatewayv1.NewGatewayControlServiceClient(conn).Pair(ctx,
		&gatewayv1.PairRequest{PairingCode: code, KernelId: kernelCN}, grpc.Peer(&pr))
	if err != nil {
		return nil, err
	}
	ti, ok := pr.AuthInfo.(credentials.TLSInfo)
	if !ok || len(ti.State.PeerCertificates) == 0 {
		return nil, errors.New("握手信息里没有服务端证书")
	}
	observed := gwcrypto.CertFingerprintSHA256(ti.State.PeerCertificates[0])
	if resp.GetServerCertFingerprint() != observed {
		return nil, fmt.Errorf("配对响应的指纹 %q 与握手所见 %q 不一致", resp.GetServerCertFingerprint(), observed)
	}
	return &fakeKernel{cert: cert, serverFP: observed, gatewayID: resp.GetGatewayId()}, nil
}

// pinnedConfig 返回固定服务端指纹 fp、出示 cert 的 mTLS 配置。
func pinnedConfig(cert tls.Certificate, fp string) (*tls.Config, error) {
	return gwcrypto.NewPinnedClientTLSConfig(cert, fp)
}

// dial 以配对时固定的指纹与证书建立到 addr 的连接。
func (k *fakeKernel) dial(addr string) (*grpc.ClientConn, error) {
	cfg, err := pinnedConfig(k.cert, k.serverFP)
	if err != nil {
		return nil, err
	}
	return dialTLS(addr, cfg)
}

// kernelSession 是一条已建立心跳流的连接。
type kernelSession struct {
	conn *grpc.ClientConn
	ctl  gatewayv1.GatewayControlServiceClient
	echo echov1.EchoServiceClient

	cancel context.CancelFunc
	lostCh chan struct{}

	mu      sync.Mutex
	lostErr error
}

// openSession 建立到 addr 的连接与心跳流，并等到第一条 Pong（证明网关已登记这条流）。
// 此时还没有做 SyncSafetyState，网关仍处于失联保护；需要调用 [kernelSession.sync]。
func (k *fakeKernel) openSession(ctx context.Context, addr string) (*kernelSession, error) {
	conn, err := k.dial(addr)
	if err != nil {
		return nil, err
	}
	hbCtx, cancel := context.WithCancel(context.Background())
	s := &kernelSession{conn: conn, ctl: gatewayv1.NewGatewayControlServiceClient(conn), echo: echov1.NewEchoServiceClient(conn),
		cancel: cancel, lostCh: make(chan struct{})}
	stream, err := s.ctl.Heartbeat(hbCtx)
	if err != nil {
		s.close()
		return nil, fmt.Errorf("建立心跳流: %w", err)
	}
	first := make(chan struct{})
	var sendMu sync.Mutex
	send := func(seq uint64) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(&gatewayv1.HeartbeatPing{Seq: seq, SentAtNs: time.Now().UnixNano()})
	}
	if err := send(1); err != nil {
		s.close()
		return nil, fmt.Errorf("发送首条心跳: %w", err)
	}
	go func() { // 接收 Pong
		once := sync.Once{}
		for {
			if _, err := stream.Recv(); err != nil {
				s.markLost(err)
				return
			}
			once.Do(func() { close(first) })
		}
	}()
	go func() { // 定时发 Ping
		t := time.NewTicker(heartbeatInterval)
		defer t.Stop()
		for seq := uint64(2); ; seq++ {
			select {
			case <-hbCtx.Done():
				return
			case <-s.lostCh:
				return
			case <-t.C:
				if err := send(seq); err != nil {
					s.markLost(err)
					return
				}
			}
		}
	}()
	select {
	case <-first:
		return s, nil
	case <-s.lostCh:
		err := s.lostReason()
		s.close()
		return nil, fmt.Errorf("心跳流在首条 Pong 前断开: %w", err)
	case <-ctx.Done():
		s.close()
		return nil, ctx.Err()
	case <-time.After(rpcTimeout):
		s.close()
		return nil, errors.New("等待首条 Pong 超时")
	}
}

func (s *kernelSession) markLost(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lostErr == nil {
		s.lostErr = err
		close(s.lostCh)
	}
}

// lost 在心跳流断开（连接断开、网关结束流）时关闭。
func (s *kernelSession) lost() <-chan struct{} { return s.lostCh }

func (s *kernelSession) lostReason() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lostErr
}

// close 停止心跳并关闭连接。
func (s *kernelSession) close() {
	s.cancel()
	_ = s.conn.Close()
}

// sync 向网关下发急停状态并核对回显的 nonce。
func (s *kernelSession) sync(ctx context.Context, halted bool) (*gatewayv1.SyncSafetyStateResponse, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	nonce := hex.EncodeToString(b[:])
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	resp, err := s.ctl.SyncSafetyState(ctx, &gatewayv1.SyncSafetyStateRequest{Halted: halted, ReconcileNonce: nonce})
	if err != nil {
		return nil, err
	}
	if resp.GetReconcileNonce() != nonce {
		return nil, fmt.Errorf("nonce 不一致：发 %q 回 %q", nonce, resp.GetReconcileNonce())
	}
	return resp, nil
}

// echoOnce 调用一元 Echo，返回响应与耗时。opts 可带 grpc.WaitForReady 等。
func echoOnce(ctx context.Context, c echov1.EchoServiceClient, msg string, opts ...grpc.CallOption) (*echov1.EchoResponse, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	start := time.Now()
	resp, err := c.Echo(ctx, &echov1.EchoRequest{Message: msg}, opts...)
	return resp, time.Since(start), err
}

// echoStreamRounds 开一条双向流，依次发 msgs 并逐条等回显，返回每一轮的往返耗时与插件上报的 pid，最后正常关闭流。
func echoStreamRounds(ctx context.Context, c echov1.EchoServiceClient, msgs []string) (rtts []time.Duration, pid int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*rpcTimeout)
	defer cancel()
	st, err := c.EchoStream(ctx)
	if err != nil {
		return nil, 0, err
	}
	for _, m := range msgs {
		start := time.Now()
		if err := st.Send(&echov1.EchoStreamRequest{Message: m}); err != nil {
			return rtts, pid, fmt.Errorf("发送 %q: %w", m, err)
		}
		resp, err := st.Recv()
		if err != nil {
			return rtts, pid, fmt.Errorf("接收 %q 的回显: %w", m, err)
		}
		rtts = append(rtts, time.Since(start))
		if resp.GetMessage() != m {
			return rtts, pid, fmt.Errorf("回显 %q 与发送的 %q 不一致", resp.GetMessage(), m)
		}
		pid = resp.GetPid()
	}
	if err := st.CloseSend(); err != nil {
		return rtts, pid, err
	}
	if _, err := st.Recv(); !errors.Is(err, io.EOF) {
		return rtts, pid, fmt.Errorf("关闭发送端后期望流以 EOF 结束，实际 %v", err)
	}
	return rtts, pid, nil
}

// codeOf 返回错误的 gRPC 状态码（nil 为 OK）。
func codeOf(err error) codes.Code { return status.Code(err) }

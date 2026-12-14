package gatewayclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"

	"github.com/xiaoapple0/duohelm/internal/egress"
)

// connectTimeout 是单次建连（拨号 + TLS 握手）的时限。
const connectTimeout = 15 * time.Second

// dialDiagnostics 记录一次建连里 gRPC 吞掉的两类真实错误：egress 拒绝 / 拨号失败，以及 TLS 握手失败（含指纹固定）。
// gRPC 的连接状态只会告诉我们“TransientFailure”，不记录它们就无法向调用方给出可判别的原因。
type dialDiagnostics struct {
	mu           sync.Mutex
	dialErr      error
	handshakeErr error
}

func (d *dialDiagnostics) setDial(err error) {
	d.mu.Lock()
	d.dialErr = err
	d.mu.Unlock()
}

func (d *dialDiagnostics) setHandshake(err error) {
	d.mu.Lock()
	d.handshakeErr = err
	d.mu.Unlock()
}

// cause 返回最能说明失败的错误：握手错误优先（说明已经连上、是身份校验失败），其次拨号错误。
func (d *dialDiagnostics) cause() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return errors.Join(d.handshakeErr, d.dialErr)
}

// recordDial 包装拨号函数，只记录失败原因，不改变拨号行为。
func (d *dialDiagnostics) recordDial(dial func(ctx context.Context, address string) (net.Conn, error)) func(ctx context.Context, address string) (net.Conn, error) {
	return func(ctx context.Context, address string) (net.Conn, error) {
		c, err := dial(ctx, address)
		if err != nil {
			d.setDial(err)
		}
		return c, err
	}
}

// recordingCreds 包装 TLS 传输凭据，只用来记录握手错误，不改变握手行为。
type recordingCreds struct {
	credentials.TransportCredentials
	diag *dialDiagnostics
}

func (r recordingCreds) ClientHandshake(ctx context.Context, authority string, conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	c, info, err := r.TransportCredentials.ClientHandshake(ctx, authority, conn)
	if err != nil {
		r.diag.setHandshake(err)
	}
	return c, info, err
}

// Clone 必须覆写：内嵌的 Clone 返回裸 TLS 凭据，会让记录悄悄失效。
func (r recordingCreds) Clone() credentials.TransportCredentials {
	return recordingCreds{TransportCredentials: r.TransportCredentials.Clone(), diag: r.diag}
}

// openConn 经 egress 向 addr 建立一条 mTLS 连接并等到握手完成（Ready）。addr 必须在出站白名单内（见 [Manager.allowedTargets]），
// 否则 egress 在发出任何数据包之前就拒绝，错误满足 errors.Is(err, egress.ErrNotAllowed)。
// 失败时连接已关闭，错误保留底层原因（指纹不符满足 errors.Is(err, gwcrypto.ErrFingerprintMismatch)）。
//
// grpc-go 对 TLS 1.3 的客户端证书拒绝要到首个 RPC 才暴露，所以 Ready 只说明服务端证书通过了固定；调用方还须做一次受保护的 RPC 确认。
func (m *Manager) openConn(ctx context.Context, addr string, tlsCfg *tls.Config) (*grpc.ClientConn, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	diag := &dialDiagnostics{}
	conn, err := grpc.NewClient("passthrough:///"+addr, // passthrough：不让 dns resolver 在白名单检查之前解析主机名
		grpc.WithTransportCredentials(recordingCreds{TransportCredentials: credentials.NewTLS(tlsCfg), diag: diag}),
		grpc.WithContextDialer(diag.recordDial(egress.GRPCDialer(m.policy))), // 唯一的拨号入口：白名单外的目标在发包前被拒绝
		grpc.WithNoProxy(), // 不读取 HTTP_PROXY 等环境变量，否则代理地址会被交给拨号器
	)
	if err != nil {
		return nil, fmt.Errorf("gatewayclient: 创建到 %s 的连接: %w", addr, err)
	}
	conn.Connect()
	for {
		switch s := conn.GetState(); s {
		case connectivity.Ready:
			return conn, nil
		case connectivity.TransientFailure, connectivity.Shutdown:
			_ = conn.Close()
			cause := diag.cause()
			if cause == nil {
				cause = errors.New("连接失败")
			}
			return nil, fmt.Errorf("gatewayclient: 连接网关 %s 失败: %w", addr, cause)
		default:
			if !conn.WaitForStateChange(ctx, s) {
				_ = conn.Close()
				return nil, errors.Join(fmt.Errorf("gatewayclient: 连接网关 %s 超时或被取消: %w", addr, ctx.Err()), diag.cause())
			}
		}
	}
}

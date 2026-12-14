package auth

import (
	"context"
	"crypto/tls"
	"errors"
	"slices"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

// PairMethod 是未通过已配对内核认证的连接唯一允许调用的方法（取自生成代码，避免与契约漂移）。
const PairMethod = gatewayv1.GatewayControlService_Pair_FullMethodName

type peerKey struct{}

// PeerFromContext 返回拦截器放进 ctx 的客户端身份（握手出示的证书与是否已配对）。
// ctx 没有经过拦截器时返回零值（未出示证书、未配对）。Pair 的实现以它里面的证书为准。
func PeerFromContext(ctx context.Context) gwcrypto.PeerAuth {
	pa, _ := ctx.Value(peerKey{}).(gwcrypto.PeerAuth)
	return pa
}

// authenticate 由 ctx 里 peer 的 TLS 握手状态与实时白名单推导客户端身份；
// 不是 TLS 连接或没有对端证书时返回零值（fail closed）。
func authenticate(ctx context.Context, allowed func() []string) gwcrypto.PeerAuth {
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

// errUnauthenticated 对所有被拒绝的方法使用同一条信息，不回显方法名之外的任何内容。
func errUnauthenticated() error {
	return status.Error(codes.Unauthenticated, "gateway: 连接未通过已配对内核认证，只允许调用 Pair")
}

// permitted 判定一次调用是否放行：已配对内核放行一切；其余连接只放行 [PairMethod]。
func permitted(pa gwcrypto.PeerAuth, fullMethod string) bool {
	return pa.Paired || fullMethod == PairMethod
}

// UnaryServerInterceptor 返回一元调用的认证拦截器。allowed 每次调用实时取已配对指纹白名单（如 state.Store.Fingerprints），
// 为 nil 时没有任何连接算已配对，只剩 Pair 可调用。
func UnaryServerInterceptor(allowed func() []string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		pa := authenticate(ctx, allowed)
		if !permitted(pa, info.FullMethod) {
			return nil, errUnauthenticated()
		}
		return handler(context.WithValue(ctx, peerKey{}, pa), req)
	}
}

// StreamServerInterceptor 返回流式调用的认证拦截器，语义同 [UnaryServerInterceptor]。
// 白名单只在流建立时判定一次；长流在 unpair 后的失效由 gateway/internal/server 负责：它的 Heartbeat 在每条 Ping 上重新核对白名单，并提供 Server.Isolate 供 unpair 使用。
func StreamServerInterceptor(allowed func() []string) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		pa := authenticate(ss.Context(), allowed)
		if !permitted(pa, info.FullMethod) {
			return errUnauthenticated()
		}
		return handler(srv, &authStream{ServerStream: ss, ctx: context.WithValue(ss.Context(), peerKey{}, pa)})
	}
}

// authStream 把带身份的 ctx 交给下游处理器。
type authStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *authStream) Context() context.Context { return s.ctx }

// StatusError 把配对流程的错误映射成对客户端安全的 gRPC 状态：错误文本是固定的，不含配对码、证书、路径或底层错误。
// 配对码无效 / 过期 / 已使用 / 已锁定共用同一条 PermissionDenied 信息。nil 返回 nil。
func StatusError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrNoClientCert):
		return status.Error(codes.Unauthenticated, "gateway: 握手中未出示客户端证书")
	case errors.Is(err, ErrInvalidArgument):
		return status.Error(codes.InvalidArgument, "gateway: 配对码或 kernel_id 无效")
	case errors.Is(err, ErrPairingDenied):
		return status.Error(codes.PermissionDenied, "gateway: 配对码无效、已过期、已被使用或已锁定")
	case errors.Is(err, ErrAlreadyPaired):
		return status.Error(codes.FailedPrecondition, "gateway: 网关已配对一个内核，请先在网关本机执行 unpair")
	case errors.Is(err, ErrPersist):
		return status.Error(codes.Internal, "gateway: 配对结果持久化失败，配对未成功")
	default:
		return status.Error(codes.Internal, "gateway: 内部错误")
	}
}

// NewServerTLSConfig 构造跨机监听器的服务端 TLS 配置（G1b 的可选客户端证书模式）：
// 强制 TLS 1.3；出示了客户端证书就必须命中 peers 当前的白名单，或恰逢 pairing 有有效配对会话；未出示证书的连接握手放行，
// 由 [UnaryServerInterceptor] / [StreamServerInterceptor] 限制为只能调用 Pair。opts 可追加 gwcrypto.WithClock；本包的 AllowNoClientCert 与会话回调排在 opts 之后，不会被 opts 覆盖。
func NewServerTLSConfig(serverCert tls.Certificate, peers PeerStore, pairing *Pairing, opts ...gwcrypto.Option) (*tls.Config, error) {
	if peers == nil || pairing == nil {
		return nil, errors.New("auth: peers 与 pairing 都不能为 nil")
	}
	// 调用方的 opts 在前、本包必需的选项在后：后应用者生效，误传 WithPairingSession 不能覆盖绑定到 Pairing.Active 的回调。
	all := append(slices.Clone(opts), gwcrypto.AllowNoClientCert(), gwcrypto.WithPairingSession(pairing.Active))
	return gwcrypto.NewPinnedServerTLSConfig(serverCert, peers.Fingerprints, all...)
}

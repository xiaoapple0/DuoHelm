package pluginipc

import (
	"fmt"
	"net/url"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/xiaoapple0/duohelm/internal/netguard"
)

// DialConfig 描述一次客户端建连。
type DialConfig struct {
	Transport Transport
	// Endpoint 是从就绪文件读到的端点，[Dial] 会先用 [ValidateEndpoint] 校验它。
	Endpoint string
	// AllocatedPath 是内核分配的 UDS socket 路径（TCP 忽略）。
	AllocatedPath string
	Token         Token
}

// target 构造 gRPC target：一律是 passthrough:/// 前缀，避免 grpc.NewClient 默认触发 dns resolver。
// 端点放在 URL 的 path 里并经 url.URL 转义：Windows 路径里的反斜杠与空格在未转义时会让 grpc 解析 target 失败并回退到 dns scheme；
// grpc 的 passthrough resolver 取回时会反转义，拨号器收到的就是原始端点。
func target(endpoint string) string {
	return (&url.URL{Scheme: "passthrough", Path: "/" + endpoint}).String()
}

// Dial 校验端点后创建客户端连接（grpc.NewClient 是惰性的，不会在这里联网）。
//
// 拨号一律经 internal/netguard（TCP 用 GRPCDialer("tcp")，UDS 用 GRPCDialer("unix")），只能连本机回环；
// 一元与流式 RPC 都自动附加 authorization: Bearer <token>。端点不合法时返回 [ErrInvalidEndpoint]，
// 此时没有创建连接，更不会发送 Token。
func Dial(cfg DialConfig) (*grpc.ClientConn, error) {
	if err := ValidateEndpoint(cfg.Transport, cfg.Endpoint, cfg.AllocatedPath); err != nil {
		return nil, err
	}
	network, err := cfg.Transport.network()
	if err != nil {
		return nil, err
	}
	unary, err := ClientUnaryInterceptor(cfg.Token)
	if err != nil {
		return nil, err
	}
	stream, err := ClientStreamInterceptor(cfg.Token)
	if err != nil {
		return nil, err
	}
	// netguard 的静态守卫要求 grpc.NewClient 的实参里字面出现 netguard.*，所以选项不能先攒进变量。
	conn, err := grpc.NewClient(target(cfg.Endpoint),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(netguard.GRPCDialer(network)),
		// 本机 IPC 永不读取代理环境变量（防御纵深，与 netguard.NewTransport 的 Proxy: nil 一致）。
		grpc.WithNoProxy(),
		grpc.WithChainUnaryInterceptor(unary),
		grpc.WithChainStreamInterceptor(stream),
	)
	if err != nil {
		return nil, fmt.Errorf("pluginipc: 创建 gRPC 客户端: %w", err)
	}
	return conn, nil
}

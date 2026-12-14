// Package netguard 是项目自己的网络客户端共用的受控拨号入口：只允许连接本机回环，
// 非回环目标在拨号前就被拒绝，不会向网络发出任何数据包。
//
// 谁只能访问回环：本地插件通信（内核 ↔ 插件）、客户端 ↔ 内核，以及所有测试里的项目网络客户端。
// 它们都必须经由本包拨号：
//   - HTTP 客户端使用 [NewTransport]（不读取代理环境变量，https 也走同一个拨号入口）；
//   - gRPC 客户端使用 grpc.WithContextDialer(netguard.GRPCDialer("tcp"))
//     （DialContext 有 network 参数，签名与 grpc.WithContextDialer 要求的 (ctx, addr) 不同，需经 [GRPCDialer] 适配）；
//   - 其他直接拨号用 [DialContext]。
//
// 本包的测试目录里有一个静态扫描守卫，禁止项目代码绕过本包直接使用 net.Dial、
// http.DefaultClient 等（见 guard_test.go 中扫描的范围与不覆盖的情形）。
//
// 范围与限制：
//   - 只约束使用本包拨号的项目客户端，不是进程级断网：第三方库、直接系统调用、
//     尚未接入本包的代码不受约束，也不应据此声称整个进程已断网。
//   - 只约束“拨出”，不约束监听地址（net.Listen）。
//   - 远程网关、更新下载等必须连接非回环地址的通道不能放宽本包，只能经显式的允许入口
//     [github.com/xiaoapple0/duohelm/internal/egress]（精确 host:port 白名单，谁能导入它由 archtest R24 锁定）。
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

// ErrNotLoopback 表示目标不是本机回环地址（或网络类型、地址格式不受支持），拨号被拒绝。
// 用 errors.Is 判断；它也会出现在 http / gRPC 客户端返回的错误链或错误文本中。
var ErrNotLoopback = errors.New("netguard: 目标不是回环地址，拒绝拨号")

// Dialer 是只允许回环目标的拨号器，零值可用。
type Dialer struct {
	// Timeout 是单次拨号的超时，0 表示不额外限制（仍受 ctx 约束）。
	Timeout time.Duration

	// dial 只供测试注入：替换真正的底层拨号，用来证明被拒绝的目标从未走到拨号这一步。
	dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// DialContext 的签名可直接用于 http.Transport.DialContext；gRPC 的 grpc.WithContextDialer
// 只有 (ctx, addr) 两个参数，请用 [Dialer.GRPCDialer] 或 [GRPCDialer] 适配。
//
// network 只支持 tcp、tcp4、tcp6、udp、udp4、udp6 与 unix、unixgram、unixpacket
// （unix 套接字天然只在本机）。主机必须是回环 IP 字面量或 localhost：
// 其他主机名一律拒绝且不做 DNS 解析；localhost 也不经系统解析，直接拨 127.0.0.1 与 ::1。
// 空主机与未指定地址（0.0.0.0、::）同样拒绝。
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	targets, err := resolve(network, address)
	if err != nil {
		return nil, err
	}
	dial := d.dial
	if dial == nil {
		dial = d.netDialer().DialContext
	}
	if len(targets) == 1 {
		return dial(ctx, network, targets[0])
	}
	var errs []error
	for _, target := range targets {
		conn, err := dial(ctx, network, target)
		if err == nil {
			return conn, nil
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errors.Join(errs...)
}

// netDialer 返回带第二道检查的底层拨号器：Control 在解析出具体 IP 之后、connect 之前再校验一次，
// 即使第一道检查被绕过或主机名在解析后指向非回环地址，连接也不会发出。
func (d *Dialer) netDialer() *net.Dialer {
	return &net.Dialer{Timeout: d.Timeout, Control: control}
}

// GRPCDialer 把 DialContext 适配成 grpc.WithContextDialer 要求的 (ctx, addr) 签名，
// network 固定为调用方给定的值（gRPC 的 TCP 通道用 "tcp"，unix socket 用 "unix"）。
func (d *Dialer) GRPCDialer(network string) func(ctx context.Context, address string) (net.Conn, error) {
	return func(ctx context.Context, address string) (net.Conn, error) {
		return d.DialContext(ctx, network, address)
	}
}

var defaultDialer = &Dialer{}

// GRPCDialer 使用零值 [Dialer]，见 [Dialer.GRPCDialer]：
// grpc.NewClient(target, grpc.WithContextDialer(netguard.GRPCDialer("tcp")), ...)。
func GRPCDialer(network string) func(ctx context.Context, address string) (net.Conn, error) {
	return defaultDialer.GRPCDialer(network)
}

// DialContext 使用零值 [Dialer] 拨号。
func DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return defaultDialer.DialContext(ctx, network, address)
}

// NewTransport 返回只能拨回环的 http.Transport。Proxy 显式为 nil：环境变量里的代理
// 既可能把请求带到外网，也会绕开对目标地址的检查，所以不读取。
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// NewHTTPClient 返回使用 [NewTransport] 的 http.Client。
func NewHTTPClient() *http.Client {
	return &http.Client{Transport: NewTransport()}
}

// resolve 做第一道检查（拨号前，纯字符串判断，不做任何网络访问），并返回要实际拨的目标地址。
func resolve(network, address string) ([]string, error) {
	switch network {
	case "unix", "unixgram", "unixpacket":
		return []string{address}, nil
	case "tcp", "tcp4", "tcp6", "udp", "udp4", "udp6":
	default:
		return nil, fmt.Errorf("%w: 不支持的网络类型 %q", ErrNotLoopback, network)
	}

	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("%w: 无法解析地址 %q: %v", ErrNotLoopback, address, err)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Unmap().IsLoopback() {
			return []string{address}, nil
		}
		return nil, fmt.Errorf("%w: %s", ErrNotLoopback, address)
	}
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		v4, v6 := net.JoinHostPort("127.0.0.1", port), net.JoinHostPort("::1", port)
		switch {
		case strings.HasSuffix(network, "4"):
			return []string{v4}, nil
		case strings.HasSuffix(network, "6"):
			return []string{v6}, nil
		}
		return []string{v4, v6}, nil
	}
	return nil, fmt.Errorf("%w: 主机名 %q 不会被解析（只允许回环 IP 字面量与 localhost）", ErrNotLoopback, host)
}

// control 是第二道检查。address 在这里已经是解析后的 ip:port；unix 套接字是路径，天然只在本机。
func control(network, address string, _ syscall.RawConn) error {
	if strings.HasPrefix(network, "unix") {
		return nil
	}
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !ap.Addr().Unmap().IsLoopback() {
		return fmt.Errorf("%w: %s", ErrNotLoopback, address)
	}
	return nil
}

package remote

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
)

// ErrTLSRequired 表示监听地址不是回环地址、却没有配置 TLS。它总是与 [ErrInvalid] 一起返回（errors.Is 对两者都成立）。
// 本包没有任何“允许非回环明文”的开关：要监听非回环地址，唯一的办法是配置 TLS。
var ErrTLSRequired = errors.New("remote: 非回环监听地址必须启用 TLS")

// IsLoopbackAddr 报告 addr（host:port）的主机部分是否是回环 IP 字面量（127.0.0.0/8、::1，以及映射到它们的
// IPv4-mapped IPv6 形式）。
//
// 口径是 Fail-Closed 的“只认 IP 字面量”：localhost 与其他任何主机名不算回环（解析结果取决于 hosts 文件与 DNS，
// 不能当作安全边界），0.0.0.0 与 :: 监听全部网卡也不算回环。addr 不合规时返回满足 errors.Is(err, [ErrInvalid]) 的错误。
func IsLoopbackAddr(addr string) (bool, error) {
	if err := validateListenAddr(addr); err != nil {
		return false, err
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil { // validateListenAddr 已经校验过，这里只是不吞错误
		return false, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false, nil // 主机名：不是回环
	}
	return ip.Unmap().IsLoopback(), nil
}

// CheckListen 校验“监听地址 + TLS 模式”的组合，是 TLS 强制的唯一判定点：
//
//   - mode 是 [TLSAutoCA] 或 [TLSFiles]：任何合法的监听地址都可以（回环地址同样可以用 HTTPS）；
//   - mode 为空表示没有配置 TLS：只有回环地址允许（本机经 ssh -L 访问的场景），非回环地址返回
//     满足 errors.Is(err, [ErrTLSRequired]) 与 errors.Is(err, [ErrInvalid]) 的错误；
//   - 其他取值一律返回 [ErrInvalid]。
//
// “mode 为空”不是一个可以随手打开的开关，而是“根本没有 TLS 配置”：[NewTLS] 不接受它，也不存在其他
// 选项或布尔字段能让非回环地址跳过 TLS（guard_tls_test.go 机械检查选项结构里没有这类字段）。
func CheckListen(addr string, mode TLSMode) error {
	loopback, err := IsLoopbackAddr(addr)
	if err != nil {
		return err
	}
	switch mode {
	case TLSAutoCA, TLSFiles:
		return nil
	case "":
		if loopback {
			return nil
		}
		return fmt.Errorf("%w: %w（监听地址 %q）", ErrInvalid, ErrTLSRequired, addr)
	default:
		return fmt.Errorf("%w: 未知 tls_mode %q", ErrInvalid, string(mode))
	}
}

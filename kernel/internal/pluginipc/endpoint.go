package pluginipc

import (
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
)

// parseLoopbackTCP 严格解析 127.0.0.1:<port>：主机必须逐字等于 127.0.0.1（拒绝 localhost、IPv6、0.0.0.0、
// 其他 127.x 与任何带空白/用户信息/路径的写法），端口必须是不带前导零与符号的十进制整数。
func parseLoopbackTCP(ep string, minPort int) error {
	host, port, err := net.SplitHostPort(ep)
	if err != nil {
		return fmt.Errorf("%w: %q 不是 host:port", ErrInvalidEndpoint, ep)
	}
	// SplitHostPort 会剥掉方括号（"[127.0.0.1]:80" 得到 host=127.0.0.1），所以还要对整串做字面比对。
	if host != "127.0.0.1" || ep != "127.0.0.1:"+port {
		return fmt.Errorf("%w: %q 的主机必须逐字等于 127.0.0.1", ErrInvalidEndpoint, ep)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < minPort || n > 65535 || strconv.Itoa(n) != port {
		return fmt.Errorf("%w: %q 的端口必须是 %d..65535 的十进制整数", ErrInvalidEndpoint, ep, minPort)
	}
	return nil
}

// checkUDSPath 检查 UDS 路径：绝对路径、无 NUL、不超过 [MaxUDSPathLen] 字节。
func checkUDSPath(p string) error {
	switch {
	case p == "":
		return fmt.Errorf("%w: UDS 路径为空", ErrInvalidEndpoint)
	case strings.ContainsRune(p, 0):
		return fmt.Errorf("%w: UDS 路径含 NUL", ErrInvalidEndpoint)
	case !filepath.IsAbs(p):
		return fmt.Errorf("%w: UDS 路径 %q 不是绝对路径", ErrInvalidEndpoint, p)
	case len(p) > MaxUDSPathLen:
		return fmt.Errorf("%w: %w: UDS 路径 %d 字节，超过安全上限 %d", ErrInvalidEndpoint, ErrSocketPathTooLong, len(p), MaxUDSPathLen)
	}
	return nil
}

// ValidateEndpoint 校验内核从就绪文件读到的端点，必须在拨号之前调用。
// UDS：endpoint 必须逐字等于内核分配的路径 allocated（allocated 本身须是合规的短绝对路径）；
// TCP：必须严格是 127.0.0.1:<1..65535>（allocated 被忽略）。
// 所有失败都返回包装了 [ErrInvalidEndpoint] 的错误；错误信息只含端点，不含 Token。
func ValidateEndpoint(t Transport, endpoint, allocated string) error {
	switch t {
	case TransportTCP:
		return parseLoopbackTCP(endpoint, 1)
	case TransportUDS:
		if err := checkUDSPath(allocated); err != nil {
			return err
		}
		if endpoint != allocated {
			return fmt.Errorf("%w: 端点 %q 与内核分配的路径 %q 不一致", ErrInvalidEndpoint, endpoint, allocated)
		}
		return nil
	}
	return fmt.Errorf("%w: 未知传输 %q", ErrInvalidEndpoint, string(t))
}

// Listen 是服务端侧的对称构件：校验监听端点后在本机监听。
// TCP 只允许绑定 127.0.0.1（端口 0..65535，0 表示由 OS 分配）；UDS 要求短绝对路径，并在 POSIX 上把 socket 权限收紧到 0600。
// 返回的 Listener 的实际地址（Addr().String()）就是应写入就绪文件的端点。
func Listen(t Transport, endpoint string) (net.Listener, error) {
	switch t {
	case TransportTCP:
		if err := parseLoopbackTCP(endpoint, 0); err != nil {
			return nil, err
		}
		return net.Listen("tcp", endpoint)
	case TransportUDS:
		if err := checkUDSPath(endpoint); err != nil {
			return nil, err
		}
		l, err := net.Listen("unix", endpoint)
		if err != nil {
			return nil, err
		}
		if err := chmodSocket(endpoint); err != nil {
			_ = l.Close()
			return nil, fmt.Errorf("pluginipc: 收紧 socket 权限: %w", err)
		}
		return l, nil
	}
	return nil, fmt.Errorf("%w: 未知传输 %q", ErrInvalidEndpoint, string(t))
}

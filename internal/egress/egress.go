// Package egress 是项目里“显式允许连接非回环地址”的受控出站入口：调用方必须给出精确的
// `host:port` 目标白名单，不在白名单内的目标在拨号前就被拒绝，不会向网络发出任何数据包。
//
// 与 [github.com/xiaoapple0/duohelm/internal/netguard] 的分工：netguard 只允许回环，不能放宽；
// 必须连接非回环地址的通道（内核 → 跨机网关、更新下载）只能经本包，且只能是白名单里的那几个地址。
// 本包不隐含放行回环：回环目标也必须出现在白名单里才会被拨出。
//
// 用法：
//   - HTTP 客户端使用 [NewTransport]（不读取代理环境变量；requireTLS 为 true 时拒绝明文 http，含重定向降级）；
//   - gRPC 客户端使用 grpc.WithContextDialer([GRPCDialer](policy))，签名与 grpc 要求的 (ctx, addr) 一致，且必须同时：
//     加 grpc.WithNoProxy()——grpc-go 在设置了 HTTP_PROXY / HTTPS_PROXY 时即使有自定义拨号器也会把代理地址交给它，
//     白名单内的网关连接会因此被本包以 [ErrNotAllowed] 拒绝（kernel/internal/pluginipc/dial.go 同理）；
//     并让 target 带 `passthrough:///` 前缀（如 grpc.NewClient("passthrough:///gw.example.com:443", ...)）——默认的 dns resolver 会在
//     进入拨号器之前先解析主机名，拨号器收到的是 IP，既绕过“先白名单后解析”，也使主机名白名单项无法命中；
//   - 其他直接拨号用 [NewDialer] 得到的 [Dialer.DialContext]。
//
// 判定规则（全部在拨号前完成，失败即拒绝，不存在放行的兜底）：
//   - 网络类型只支持 tcp、tcp4、tcp6；unix 套接字与 udp 一律拒绝；
//   - 目标必须与白名单某一项精确相等：IP 字面量按规范化后的地址比较（IPv4 映射 IPv6 先还原，带 zone 的地址拒绝），
//     主机名只接受 ASCII、不区分大小写、忽略末尾一个点，不做通配符与后缀匹配；端口必须是 1–65535 的无符号十进制整数，
//     不接受 "+443"、前导零等写法；白名单里写法不合规的条目被忽略（等于没有这一项），不会放宽范围；
//   - 主机名先精确匹配白名单、之后才解析；解析结果只要含一个特殊地址（未指定、0.0.0.0/8、组播、链路本地、受限广播）
//     就整体拒绝，白名单里直接写特殊地址的 IP 字面量同样拒绝；私网与公网单播地址、回环地址按白名单放行；
//   - 默认的底层拨号器在 connect 之前还会对实际要连接的 IP 再做一次特殊地址检查（第二道，独立于第一道）。
//
// 范围与限制：
//   - 只约束使用本包拨号的项目客户端，不是进程级断网；第三方库、直接系统调用与尚未接入本包的代码不受约束；
//   - 只约束“拨出”，不约束监听；不校验对端身份——跨机通道必须另行做 TLS 与证书指纹固定；
//   - 白名单里的主机名由系统解析器解析，解析到哪个非特殊地址本包不再限制（身份由 TLS 保证）。
//
// 谁可以导入本包由 archtest R24 机械锁定：只有 kernel/internal/gatewayclient 与 internal/update（及各自测试）。
package egress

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

var (
	// ErrNotAllowed 表示目标不在白名单内、地址或网络类型不受支持，拨号被拒绝。用 errors.Is 判断。
	ErrNotAllowed = errors.New("egress: 目标不在出站白名单内，拒绝拨号")
	// ErrSpecialAddress 表示目标（或其解析结果）是特殊地址（未指定、组播、链路本地等），即使在白名单内也拒绝拨号。
	ErrSpecialAddress = errors.New("egress: 目标是特殊地址，拒绝拨号")
	// ErrPlaintext 表示 [NewTransport] 的 requireTLS 为 true 时收到了非 https 请求（含重定向降级），请求被拒绝。
	ErrPlaintext = errors.New("egress: 要求 TLS，拒绝非 https 请求")
)

// DefaultDialTimeout 是 [NewDialer] 给单次连接尝试设置的默认超时（仍受 ctx 约束）。
const DefaultDialTimeout = 30 * time.Second

// Policy 是出站白名单。Allow 与 AllowFunc 的并集生效；两者都为空时拒绝一切目标。
type Policy struct {
	// Allow 是静态白名单，每项是 `host:port`（IPv6 写 `[addr]:port`）。[NewDialer] 会复制它。
	Allow []string
	// AllowFunc 返回当前白名单，每次拨号都会重新调用（例如取自已配对网关的地址表，增删立即生效）。
	// 它可能被并发调用，调用方负责自身的并发安全；返回 nil 表示当前没有任何允许目标。
	AllowFunc func() []string
}

// Dialer 是按白名单拨号的拨号器。由 [NewDialer] 创建，可并发使用。
type Dialer struct {
	// Timeout 是单次连接尝试的超时，0 表示不额外限制（仍受 ctx 约束）。NewDialer 默认 [DefaultDialTimeout]。
	Timeout time.Duration

	allow     []string
	allowFunc func() []string

	// dial 与 lookup 只供测试注入：替换真正的底层拨号与 DNS 解析，用来证明被拒绝的目标从未走到这两步。
	dial   func(ctx context.Context, network, address string) (net.Conn, error)
	lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// NewDialer 返回按 p 白名单拨号的 [Dialer]。
func NewDialer(p Policy) *Dialer {
	return &Dialer{
		Timeout:   DefaultDialTimeout,
		allow:     append([]string(nil), p.Allow...),
		allowFunc: p.AllowFunc,
	}
}

// GRPCDialer 返回 grpc.WithContextDialer 要求的 (ctx, addr) 签名的拨号函数，网络固定为 tcp。
// 使用时必须配套 grpc.WithNoProxy() 与 `passthrough:///` 前缀的 target，原因见包注释。
func GRPCDialer(p Policy) func(ctx context.Context, address string) (net.Conn, error) {
	return NewDialer(p).GRPCDialer()
}

// GRPCDialer 把 [Dialer.DialContext] 适配成 (ctx, addr) 签名，网络固定为 tcp。
func (d *Dialer) GRPCDialer() func(ctx context.Context, address string) (net.Conn, error) {
	return func(ctx context.Context, address string) (net.Conn, error) {
		return d.DialContext(ctx, "tcp", address)
	}
}

// DialContext 的签名可直接用于 http.Transport.DialContext。规则见包注释。
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, fmt.Errorf("%w: 不支持的网络类型 %q", ErrNotAllowed, network)
	}
	t, err := parseTarget(address)
	if err != nil {
		return nil, fmt.Errorf("%w: 无法解析地址 %q: %v", ErrNotAllowed, address, err)
	}
	if !d.allowed(t.key) {
		return nil, fmt.Errorf("%w: %s", ErrNotAllowed, address)
	}

	var ips []netip.Addr
	if t.ip.IsValid() {
		if isSpecial(t.ip) {
			return nil, fmt.Errorf("%w: %s", ErrSpecialAddress, address)
		}
		ips = []netip.Addr{t.ip}
	} else {
		var err error
		if ips, err = d.resolve(ctx, network, t.host); err != nil {
			return nil, err
		}
	}
	ips = filterFamily(ips, network)
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: %s 没有符合网络类型 %s 的地址", ErrNotAllowed, address, network)
	}

	dial := d.dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: d.Timeout, Control: control}).DialContext
	}
	var errs []error
	for _, ip := range ips {
		conn, err := dial(ctx, network, netip.AddrPortFrom(ip, t.port).String())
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

// allowed 判断规范化后的目标 key 是否在当前白名单里。白名单每次拨号重新取值，写法不合规的条目被忽略。
func (d *Dialer) allowed(key string) bool {
	match := func(list []string) bool {
		for _, entry := range list {
			if t, err := parseTarget(entry); err == nil && t.key == key {
				return true
			}
		}
		return false
	}
	if match(d.allow) {
		return true
	}
	return d.allowFunc != nil && match(d.allowFunc())
}

// resolve 解析白名单内的主机名。结果里出现任何特殊地址就整体拒绝（不挑出“好的”地址继续拨）。
func (d *Dialer) resolve(ctx context.Context, network, host string) ([]netip.Addr, error) {
	lookup := d.lookup
	if lookup == nil {
		lookup = lookupNetIP
	}
	raw, err := lookup(ctx, network, host)
	if err != nil {
		return nil, fmt.Errorf("egress: 解析 %q: %w", host, err)
	}
	ips := make([]netip.Addr, 0, len(raw))
	for _, ip := range raw {
		ip = ip.Unmap()
		if isSpecial(ip) {
			return nil, fmt.Errorf("%w: %q 解析到 %s", ErrSpecialAddress, host, ip)
		}
		ips = append(ips, ip)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("egress: 解析 %q 没有返回任何地址", host)
	}
	return ips, nil
}

func lookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	family := "ip"
	switch {
	case strings.HasSuffix(network, "4"):
		family = "ip4"
	case strings.HasSuffix(network, "6"):
		family = "ip6"
	}
	return net.DefaultResolver.LookupNetIP(ctx, family, host)
}

// filterFamily 按 network 的 4 / 6 后缀过滤地址族；纯 tcp 不过滤。
func filterFamily(ips []netip.Addr, network string) []netip.Addr {
	if network == "tcp" {
		return ips
	}
	var out []netip.Addr
	for _, ip := range ips {
		if (network == "tcp4") == ip.Is4() {
			out = append(out, ip)
		}
	}
	return out
}

// control 是第二道检查：address 在这里已经是解析后的 ip:port，特殊地址在 connect 之前被拒绝。
func control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || isSpecial(ap.Addr()) {
		return fmt.Errorf("%w: %s", ErrSpecialAddress, address)
	}
	return nil
}

// isSpecial 判断 ip 是否是特殊地址：无效、未指定、0.0.0.0/8、组播、链路本地（单播与组播）、IPv4 受限广播。
// 回环、私网与公网单播都不是特殊地址：回环是否可拨完全由白名单决定。
func isSpecial(ip netip.Addr) bool {
	// 无效与带 zone 的地址在 Unmap 之前判定：Unmap 会丢掉 IPv4 映射 IPv6 地址上的 zone。
	// 调用方不得事先抹掉 zone（resolve、control 都原样传入），否则这里的 fail-closed 判定就成了死代码。
	if !ip.IsValid() || ip.Zone() != "" {
		return true
	}
	ip = ip.Unmap()
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	if ip.Is4() {
		b := ip.As4()
		return b[0] == 0 || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255})
	}
	return false
}

// target 是规范化后的目标。ip 有效时 host 为空，否则 host 是小写主机名。
type target struct {
	ip   netip.Addr
	host string
	port uint16
	key  string // 规范化后的 "ip:port" 或 "host:port"，只用于白名单比较
}

// parseTarget 严格解析并规范化 `host:port`。白名单条目与拨号目标共用同一套口径。
func parseTarget(address string) (target, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return target{}, err
	}
	port, err := parsePort(portStr)
	if err != nil {
		return target{}, err
	}
	t := target{port: port}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return target{}, errors.New("不接受带 zone 的地址")
		}
		t.ip = ip.Unmap()
		t.key = netip.AddrPortFrom(t.ip, port).String()
		return t, nil
	}
	name, err := normalizeHostname(host)
	if err != nil {
		return target{}, err
	}
	t.host = name
	t.key = net.JoinHostPort(name, portStr)
	return t, nil
}

// parsePort 只接受 1–65535 的无前导零十进制整数（strconv.Atoi 会放过 "+443" 与 "0443"）。
func parsePort(s string) (uint16, error) {
	if s == "" || len(s) > 5 || (len(s) > 1 && s[0] == '0') {
		return 0, fmt.Errorf("非法端口 %q", s)
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("非法端口 %q", s)
		}
		n = n*10 + int(c-'0')
	}
	if n < 1 || n > 65535 {
		return 0, fmt.Errorf("端口 %q 超出范围", s)
	}
	return uint16(n), nil
}

// normalizeHostname 返回小写、去掉末尾一个点的主机名。只接受 ASCII 字母、数字、连字符与下划线组成的标签，
// 标签不得为空、超过 63 字节，整体不超过 253 字节；最后一个标签不能全是数字（拒绝 "2130706433"、"0x7f.1" 这类
// 会被某些解析器当成 IP 的写法，真正的顶级域名从不全是数字）。
func normalizeHostname(host string) (string, error) {
	// 先逐字节确认是 ASCII 再转小写：strings.ToLower 按 Unicode 折叠，会把开尔文符号 U+212A 变成 ASCII 的 'k' 而通过后面的字符检查。
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return "", fmt.Errorf("非法主机名 %q：只接受 ASCII", host)
		}
	}
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "" || len(h) > 253 {
		return "", errors.New("主机名为空或过长")
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if l == "" || len(l) > 63 {
			return "", fmt.Errorf("非法主机名 %q", host)
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
				return "", fmt.Errorf("非法主机名 %q", host)
			}
		}
	}
	last := labels[len(labels)-1]
	allDigits := true
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return "", fmt.Errorf("非法主机名 %q：最后一个标签不能全是数字", host)
	}
	return h, nil
}

// Transport 是白名单出站的 HTTP 传输：内嵌的 *http.Transport 只经 [Dialer] 拨号且不读取代理环境变量；
// requireTLS 为 true 时，非 https 的请求（含重定向到 http）在拨号前以 [ErrPlaintext] 拒绝。
type Transport struct {
	*http.Transport
	requireTLS bool
}

// NewTransport 返回按 p 白名单出站的 [Transport]，可直接作为 http.Client 的 Transport。
// Proxy 显式为 nil：环境变量里的代理既可能把请求带到白名单之外，也会绕开对目标地址的检查，所以不读取。
func NewTransport(p Policy, requireTLS bool) *Transport {
	return newTransport(NewDialer(p), requireTLS)
}

func newTransport(d *Dialer, requireTLS bool) *Transport {
	return &Transport{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           d.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
		requireTLS: requireTLS,
	}
}

// Clone 返回带同样 requireTLS 约束的副本。必须覆写：内嵌的 (*http.Transport).Clone 只会返回裸 *http.Transport，
// 调用方把它当 RoundTripper 用就悄悄丢掉了 [ErrPlaintext] 检查。
func (t *Transport) Clone() *Transport {
	return &Transport{Transport: t.Transport.Clone(), requireTLS: t.requireTLS}
}

// RoundTrip 实现 http.RoundTripper；requireTLS 时先拒绝非 https 请求（按约定关闭请求体）。
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.requireTLS && (req.URL == nil || req.URL.Scheme != "https") {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%w: %s", ErrPlaintext, redactedURL(req))
	}
	return t.Transport.RoundTrip(req)
}

// redactedURL 只给出 scheme://host，不回显路径与查询（可能含令牌）。
func redactedURL(req *http.Request) string {
	if req.URL == nil {
		return "<nil URL>"
	}
	return req.URL.Scheme + "://" + req.URL.Host
}

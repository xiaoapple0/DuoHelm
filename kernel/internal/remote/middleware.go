package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
)

const (
	// APIPathPrefix 是远程服务上控制 API 的路径前缀：/api/ 之下的请求适用 noFramedAPI 与“只收 POST”。
	APIPathPrefix = "/api"
	// DefaultLastSeenInterval 是 [Security] 更新设备 last_seen_ns 的默认最小间隔。
	DefaultLastSeenInterval = time.Minute
)

// SecurityOptions 配置 [Security]。
type SecurityOptions struct {
	// Auth 校验设备 Cookie；不能为空。
	Auth *Auth
	// AllowedHosts 返回当前允许的 Host 列表（配置里的 allowed_hosts；回环地址与 localhost 恒允许，不必列出）。
	// 每个请求调用一次，所以由 daemon 的热生效控制器（kernel/cmd/duohelm 的 remoteController，R3a-2）返回最新值；为 nil 时只允许回环。
	AllowedHosts func() []string
	// LastSeenInterval 是 last_seen_ns 的最小更新间隔；0 取 [DefaultLastSeenInterval]，不能为负。
	LastSeenInterval time.Duration
	// InjectAudit 把 [AuditInfo] 注入控制 API 的审计上下文，由 daemon 提供（见 [AuditInjector]）；nil 时只在本包的 context 里携带。
	InjectAudit AuditInjector
	// Logger 记录被拒绝的请求与内部错误；nil 时取 slog.Default()。日志不含 Cookie 与令牌。
	Logger *slog.Logger
}

// Security 是远程网页管理的请求安全中间件（R2a）。校验顺序固定，任一前置校验失败直接 HTTP 403 且不带任何 CORS 响应头：
//
//  1. Host 必须命中回环（127.0.0.0/8、::1、localhost）或配置的允许主机，防 DNS 重绑定；
//  2. noFramedAPI：/api/ 请求带 Origin: null、Sec-Fetch-Dest 为 iframe / frame（另含 embed / object）、
//     或 Sec-Fetch-Site 为 cross-site，一律 403；
//  3. /api/ 请求只接受 POST，其他路径上的非 GET / HEAD 方法同样视为修改类；修改类请求的 Origin 必须与当前服务源
//     （https://<Host>，回环明文为 http://<Host>）严格相同；没有 Origin 时只有 Sec-Fetch-Site 为 same-origin 才放行；
//  4. 校验设备 Cookie（[Auth.Authenticate]：常量时间比对哈希、核对未吊销与未过期），成功后节流更新 last_seen_ns，
//     并把 [AuditInfo] 注入请求 context。
//
// 前三步是 [Security.Guard]，第四步是 [Security.Authenticate]，[Security.Handler] 把二者串起来。/pair/ 这类还没有 Cookie 的入口
// 只套 Guard。本层不判断角色权限（[Authorize]）与二次验证（授权令牌见 [Reauth]），也不包装 http.ResponseWriter，流式响应不受影响。
type Security struct {
	auth     *Auth
	hosts    func() []string
	interval time.Duration
	inject   AuditInjector
	log      *slog.Logger
}

// NewSecurity 构造 [Security]。
func NewSecurity(opts SecurityOptions) (*Security, error) {
	if opts.Auth == nil {
		return nil, errors.New("remote: NewSecurity 的 Auth 不能为空")
	}
	if opts.LastSeenInterval < 0 {
		return nil, fmt.Errorf("%w: last_seen 更新间隔不能为负", ErrInvalid)
	}
	if opts.LastSeenInterval == 0 {
		opts.LastSeenInterval = DefaultLastSeenInterval
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Security{auth: opts.Auth, hosts: opts.AllowedHosts, interval: opts.LastSeenInterval, inject: opts.InjectAudit, log: opts.Logger}, nil
}

// Handler 返回 Guard 与 Authenticate 串起来的中间件：先过前三步校验，再认证 Cookie。
func (s *Security) Handler(next http.Handler) http.Handler {
	return s.Guard(s.Authenticate(next))
}

// Guard 返回只做前三步校验（Host、noFramedAPI、POST 与同源 Origin）的中间件，不要求 Cookie。
func (s *Security) Guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reason := s.check(r); reason != "" {
			s.log.Warn("远程请求被安全中间件拒绝", "reason", reason, "remote", r.RemoteAddr, "method", r.Method, "path", loggablePath(r.URL.Path), "host", r.Host)
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Authenticate 返回第四步中间件：按设备 Cookie 认证。没有有效会话 401（Connect 客户端得到 unauthenticated），
// 非回环明文 403，内部错误（读库失败等）500，绝不放行。通过后节流更新 last_seen_ns（失败只记日志）、
// 把设备与 [AuditInfo] 放进 context，并经 [SecurityOptions.InjectAudit] 注入控制 API 的审计上下文。
func (s *Security) Authenticate(next http.Handler) http.Handler {
	errWriter := connect.NewErrorWriter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dev, err := s.auth.Authenticate(r)
		switch {
		case errors.Is(err, ErrUnauthenticated):
			w.Header().Set("Cache-Control", "no-store")
			cerr := connect.NewError(connect.CodeUnauthenticated, errors.New("未认证，请先在本机生成配对链接并配对此浏览器"))
			if errWriter.IsSupported(r) {
				if werr := errWriter.Write(w, r, cerr); werr != nil {
					s.log.Warn("写未认证响应出错", "error", werr)
				}
			} else {
				http.Error(w, "unauthenticated", http.StatusUnauthorized)
			}
			return
		case errors.Is(err, ErrInsecureTransport):
			s.log.Warn("远程请求被拒绝：非回环明文传输", "remote", r.RemoteAddr)
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		case err != nil:
			s.log.Error("远程认证失败（内部错误）", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		s.touch(r.Context(), dev)
		info := AuditInfo{Client: ClientWeb, DeviceID: dev.DeviceID, Role: dev.Role, RemoteAddr: remoteAddrForAudit(r.RemoteAddr)}
		ctx := context.WithValue(r.Context(), deviceCtxKey{}, dev)
		ctx = s.withAudit(ctx, info)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// WithReauthCredID 返回把二次验证所用 Passkey 的 cred_id 记入审计上下文的 context：R2b 的二次验证层在经 [Reauth.Consume] 校验授权令牌通过后用返回的 [ReauthGrant.CredID] 调用它，
// 之后写出的高危操作审计就带上 reauth_cred_id。ctx 没有经过 [Security.Authenticate]（没有 [AuditInfo]）时原样返回。
func (s *Security) WithReauthCredID(ctx context.Context, credID string) context.Context {
	info, ok := AuditInfoFrom(ctx)
	if !ok || credID == "" {
		return ctx
	}
	info.ReauthCredID = credID
	return s.withAudit(ctx, info)
}

// WithReauthGrant 返回把二次验证结果（所用路径与路径 A 的 Passkey cred_id）记入审计上下文的 context：二次验证层在经 [Reauth.Consume] 校验授权令牌通过后调用，
// 之后写出的高危操作审计就带上 reauth_method 与（路径 A 的）reauth_cred_id。ctx 没有经过 [Security.Authenticate]（没有 [AuditInfo]）或 grant 没有路径时原样返回。
func (s *Security) WithReauthGrant(ctx context.Context, grant ReauthGrant) context.Context {
	info, ok := AuditInfoFrom(ctx)
	if !ok || grant.Method == "" {
		return ctx
	}
	info.ReauthMethod = string(grant.Method)
	info.ReauthCredID = grant.CredID
	return s.withAudit(ctx, info)
}

func (s *Security) withAudit(ctx context.Context, info AuditInfo) context.Context {
	ctx = context.WithValue(ctx, auditCtxKey{}, info)
	if s.inject != nil {
		ctx = s.inject(ctx, info)
	}
	return ctx
}

// touch 节流更新 last_seen_ns：距上次不足间隔时不碰库；写失败只记日志（它只是“最近活动”展示，不影响授权）。
func (s *Security) touch(ctx context.Context, dev Device) {
	now := s.auth.clock.Now().UnixNano()
	if now-dev.LastSeenNs < int64(s.interval) {
		return
	}
	if _, err := s.auth.store.TouchDevice(ctx, dev.DeviceID, s.interval); err != nil {
		s.log.Warn("更新设备 last_seen_ns 失败", "device_id", dev.DeviceID, "error", err)
	}
}

// check 依次执行前三步校验，返回拒绝原因；空串表示放行。
func (s *Security) check(r *http.Request) string {
	var allowed []string
	if s.hosts != nil {
		allowed = s.hosts()
	}
	if !hostAllowed(r.Host, allowed) {
		return "host-not-allowed"
	}
	isAPI := isAPIPath(r.URL.Path)
	if isAPI {
		if reason := framedReason(r.Header); reason != "" {
			return reason
		}
		if r.Method != http.MethodPost {
			return "api-requires-post"
		}
	} else if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return ""
	}
	return originReason(r)
}

// isAPIPath 判断路径是否属于 /api/。先清理并小写再比较（fail-closed）：/./api/x、//api/x、/API/x 都按 API 处理。
func isAPIPath(p string) bool {
	c := strings.ToLower(path.Clean("/" + p))
	return c == APIPathPrefix || strings.HasPrefix(c, APIPathPrefix+"/")
}

// loggablePath 返回可以写进日志的请求路径：/pair/<token> 里的一次性配对令牌在被拒绝时仍然有效，绝不能落盘。
// 与 [isAPIPath] 同样先清理并小写再判断（fail-closed）：/./pair/x、//pair/x、/PAIR/x（r.URL.Path 已做百分号解码）都按配对路径处理，
// 命中时只保留 "/pair/[REDACTED]"；其他路径原样返回。
func loggablePath(p string) string {
	c := strings.ToLower(path.Clean("/" + p))
	if c == strings.TrimSuffix(PairPathPrefix, "/") || strings.HasPrefix(c, PairPathPrefix) {
		return PairPathPrefix + "[REDACTED]"
	}
	return p
}

// framedReason 实现 noFramedAPI：被嵌入、沙箱 iframe（Origin: null）或跨站发起的请求一律拒绝。每个头的每个取值都要检查。
func framedReason(h http.Header) string {
	for _, v := range h.Values("Origin") {
		if strings.EqualFold(strings.TrimSpace(v), "null") {
			return "framed-origin-null"
		}
	}
	for _, v := range h.Values("Sec-Fetch-Dest") {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "iframe", "frame", "embed", "object":
			return "framed-fetch-dest"
		}
	}
	for _, v := range h.Values("Sec-Fetch-Site") {
		if strings.EqualFold(strings.TrimSpace(v), "cross-site") {
			return "cross-site"
		}
	}
	return ""
}

// originReason 校验修改类请求的来源：恰好一个 Origin 且与当前服务源严格相同；没有 Origin 时只有浏览器明确声明 same-origin 才放行。
func originReason(r *http.Request) string {
	origins := r.Header.Values("Origin")
	switch len(origins) {
	case 0:
		sites := r.Header.Values("Sec-Fetch-Site")
		if len(sites) == 1 && strings.EqualFold(strings.TrimSpace(sites[0]), "same-origin") {
			return ""
		}
		return "origin-missing"
	case 1:
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if origins[0] == scheme+"://"+strings.ToLower(r.Host) {
			return ""
		}
		return "origin-mismatch"
	}
	return "origin-multiple"
}

// hostAllowed 判断 Host 头是否允许：回环 IP 与 localhost 恒允许；其余必须命中 allowed。
// allowed 的项不带端口时匹配该主机的任意端口，带端口（host:port）时端口也要相同。
// 解析不了的 Host（空、含非法字符、裸 IPv6、端口非法、尾点）一律不允许。
func hostAllowed(hostHeader string, allowed []string) bool {
	host, port, ok := splitHost(strings.ToLower(hostHeader))
	if !ok {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.Unmap().IsLoopback() {
		return true
	}
	if host == "localhost" {
		return true
	}
	for _, e := range allowed {
		eh, ep, ok := splitHost(strings.ToLower(e))
		if !ok || (ep != "" && ep != port) {
			continue
		}
		if eh == host {
			return true
		}
	}
	return false
}

// splitHost 把 host[:port] 或 [ipv6][:port] 拆成规范化的主机与端口（无端口时 port 为空）。IP 字面量规范化为 Unmap 后的文本形式；
// 其余只接受 [a-z0-9.-] 组成的主机名。不合法返回 ok=false。输入应已小写。
func splitHost(s string) (host, port string, ok bool) {
	hasPort := false
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return "", "", false
		}
		ip, err := netip.ParseAddr(s[1:end])
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return "", "", false
		}
		host = ip.Unmap().String()
		switch rest := s[end+1:]; {
		case rest == "":
		case rest[0] == ':':
			hasPort, port = true, rest[1:]
		default:
			return "", "", false
		}
	} else {
		switch strings.Count(s, ":") {
		case 0:
			host = s
		case 1:
			host, port, _ = strings.Cut(s, ":")
			hasPort = true
		default:
			return "", "", false // 裸 IPv6 字面量必须带方括号
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			host = ip.String() // 至多一个冒号，只可能是 IPv4
		} else if !validHostname(host) {
			return "", "", false
		}
	}
	if host == "" {
		return "", "", false
	}
	if hasPort {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", "", false
		}
	}
	return host, port, true
}

func validHostname(h string) bool {
	if h == "" || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") {
		return false
	}
	for i := range len(h) {
		c := h[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

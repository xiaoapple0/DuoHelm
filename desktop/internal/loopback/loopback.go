// Package loopback 是桌面外壳在 Windows 上的本机回环 HTTP 承载层（Issue #84 的 D2c）。
//
// 背景：Wails v3.1.0 在 Windows 上的资源处理器会把流式响应缓冲到连接结束，WatchEvents 服务端流因此延迟数十秒；
// macOS / Linux 不缓冲。所以 Windows 上由本包在 127.0.0.1:0 上监听，同时托管 web.Files() 静态页面与 /api/（交给同源反向代理），
// WebView 直接导航到 [Server.EntryURL]。纯 Go，不依赖 Wails。
//
// # 为什么必须有访问控制
//
// 回环端口对本机所有进程与所有网页可见：任何网页都可以向 http://127.0.0.1:<port>/api/ 发请求（CSRF / DNS 重绑定），
// 而代理会替请求注入内核 Token。所以每个请求按固定顺序通过四道判定，任一失败立即返回 403（固定文案，不含任何 CORS 头）：
//
//  1. Host 必须严格等于 127.0.0.1:<port>（挡 DNS 重绑定）；
//  2. Origin 缺失，或严格等于 http://127.0.0.1:<port>（入口请求要求缺失；挡跨站脚本发起的请求）；
//  3. Sec-Fetch-Site 缺失，或取值在允许集合内：入口请求只允许 none，顶层导航（Sec-Fetch-Mode: navigate）允许 none / same-origin，
//     其余请求只允许 same-origin；same-site / cross-site 与任何未知取值一律拒绝；
//  4. 凭据：入口请求必须携带未过期、未使用的一次性钥匙；其余请求必须携带有效的会话 Cookie。
//
// 同名头出现多次、取值带有意外大小写或空值都按不合规处理（Fail-Closed）。前三道失败不会消耗入口钥匙。
//
// # 一次性钥匙与会话
//
// [Server.EntryURL] 每次调用生成新的 32 字节随机钥匙（Base64URL）并作废上一把尚未使用的钥匙，默认 60 秒有效（时钟可注入）。
// GET /_auth/<钥匙> 命中后钥匙立即作废（过期的也一并清除），签发 32 字节随机会话 Cookie
// （HttpOnly; SameSite=Strict; Path=/，无 Domain，无过期时间）并 303 重定向到 /，钥匙不会留在地址栏或历史记录里。
// 会话只保存在内存里，最多保留最近 maxSessions 个（窗口销毁后重建会再次调用 EntryURL）；[Server.Close] 之后全部失效。
// 密钥与 Cookie 的比较都使用常量时间比较。
//
// 已知边界：Cookie 按主机而不是按端口隔离，浏览器会把它也发给 127.0.0.1 上的其他端口；该 Cookie 只对本服务有意义，
// 且本机同用户的进程本来就能读 api.json，所以不把它当作额外风险。Cookie 没有 Secure 标志（http 回环）。
//
// # 保密
//
// 日志只记录失败的判定名称与请求方法，不记录路径、查询串、钥匙、Cookie 或任何请求头的值；http.Server 的内部日志也走同一个 Logger。
package loopback

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/desktop/internal/proxy"
	"github.com/xiaoapple0/duohelm/web"
)

const (
	// AuthPrefix 是入口路径前缀：GET /_auth/<一次性钥匙>。
	AuthPrefix = "/_auth/"
	// CookieName 是会话 Cookie 的名字。
	CookieName = "duohelm_session"
	// DefaultKeyTTL 是一次性入口钥匙的默认有效期。
	DefaultKeyTTL = 60 * time.Second

	secretBytes = 32
	maxSessions = 16
	// 本包只使用的判定名称（日志用，不含任何请求内容）。
	gateHost       = "host"
	gateOrigin     = "origin"
	gateFetchSite  = "sec-fetch-site"
	gateCredential = "credential"
)

// Options 是 [New] 的参数。
type Options struct {
	// API 处理 /api/ 前缀的请求（生产里是 *proxy.Proxy）；必填。
	API http.Handler
	// Files 是静态页面；nil 表示 web.Files()。
	Files fs.FS
	// Clock 是入口钥匙过期使用的时钟；nil 为 proxy.SystemClock。
	Clock proxy.Clock
	// KeyTTL 是入口钥匙的有效期，0 表示 [DefaultKeyTTL]，负数是错误。
	KeyTTL time.Duration
	// Logger 记录被拒绝的请求与服务错误（不含任何秘密）；nil 表示 slog.Default()。
	Logger *slog.Logger
}

// Server 是已经在监听的回环 HTTP 服务，可并发使用。用完调用 [Server.Close]。
type Server struct {
	addr   string // 127.0.0.1:<port>，Host 必须与它严格相等
	origin string // http://127.0.0.1:<port>
	api    http.Handler
	files  fs.FS
	clock  proxy.Clock
	ttl    time.Duration
	log    *slog.Logger

	srv  *http.Server
	done chan struct{}

	mu        sync.Mutex
	key       string // 当前未使用的入口钥匙，空表示没有
	keyExpiry time.Time
	sessions  []string // 有效会话 Cookie 值，最旧在前
	closed    bool
}

// New 在 127.0.0.1:0 上开始监听并提供服务。
func New(opts Options) (*Server, error) {
	if opts.API == nil {
		return nil, errors.New("loopback: API 不能为空")
	}
	if opts.KeyTTL < 0 {
		return nil, errors.New("loopback: KeyTTL 不能为负")
	}
	s := &Server{api: opts.API, files: opts.Files, clock: opts.Clock, ttl: opts.KeyTTL, log: opts.Logger, done: make(chan struct{})}
	if s.files == nil {
		s.files = web.Files()
	}
	if s.clock == nil {
		s.clock = proxy.SystemClock
	}
	if s.ttl == 0 {
		s.ttl = DefaultKeyTTL
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("loopback: 监听失败: %w", err)
	}
	s.addr = ln.Addr().String()
	s.origin = "http://" + s.addr
	s.srv = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second, // 不设整体读写超时：WatchEvents 是长连接流
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	go func() {
		defer close(s.done)
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("回环服务异常退出", "error", err.Error())
		}
	}()
	return s, nil
}

// Addr 返回监听地址 127.0.0.1:<port>。
func (s *Server) Addr() string { return s.addr }

// EntryURL 生成一把新的一次性入口钥匙并返回 http://127.0.0.1:<port>/_auth/<钥匙>，上一把尚未使用的钥匙随之作废。
// 服务已关闭时返回空串。
func (s *Server) EntryURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ""
	}
	s.key = newSecret()
	s.keyExpiry = s.clock.Now().Add(s.ttl)
	return s.origin + AuthPrefix + s.key
}

// Close 停止服务、断开所有连接并使全部钥匙与会话失效；可重复调用。
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	s.key = ""
	s.sessions = nil
	s.mu.Unlock()
	err := s.srv.Close()
	<-s.done
	return err
}

// ServeHTTP 实现 http.Handler：先过四道判定，再路由到入口、/api/ 或静态页面。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")

	entry := strings.HasPrefix(r.URL.Path, AuthPrefix)
	if g := s.checkHeaders(r, entry); g != "" {
		s.deny(w, r, g)
		return
	}
	if entry {
		s.serveEntry(w, r)
		return
	}
	if !s.validSession(r) {
		s.deny(w, r, gateCredential)
		return
	}
	if strings.HasPrefix(r.URL.Path, proxy.APIPrefix) {
		s.api.ServeHTTP(w, r)
		return
	}
	serveStatic(w, r, s.files)
}

// checkHeaders 依次执行前三道判定，返回失败的判定名称，全部通过返回空串。
func (s *Server) checkHeaders(r *http.Request, entry bool) string {
	// 1. Host：严格相等（含端口，区分大小写，不接受尾点或别名）。
	if r.Host != s.addr {
		return gateHost
	}
	// 2. Origin：头存在就必须恰好一个且严格等于本源；入口请求不允许带 Origin。
	if v, present := r.Header["Origin"]; present && (entry || len(v) != 1 || v[0] != s.origin) {
		return gateOrigin
	}
	// 3. Sec-Fetch-Site：头存在就必须恰好一个且在允许集合内（same-site / cross-site / 未知取值都不在其中）。
	if v, present := r.Header["Sec-Fetch-Site"]; present {
		navigate := r.Header.Get("Sec-Fetch-Mode") == "navigate"
		if len(v) != 1 || !siteAllowed(v[0], entry, navigate) {
			return gateFetchSite
		}
	}
	return ""
}

func siteAllowed(site string, entry, navigate bool) bool {
	switch {
	case entry:
		return site == "none"
	case navigate:
		return site == "none" || site == "same-origin"
	default:
		return site == "same-origin"
	}
}

// deny 返回固定文案的 403：不回显任何请求内容，不设置任何 Access-Control-* 头。
func (s *Server) deny(w http.ResponseWriter, r *http.Request, gate string) {
	s.log.Warn("回环请求被拒绝", "gate", gate, "method", r.Method)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte("forbidden\n"))
}

// serveEntry 处理 GET /_auth/<钥匙>：钥匙有效则签发会话 Cookie 并 303 到 /。
func (s *Server) serveEntry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.deny(w, r, gateCredential)
		return
	}
	session, ok := s.redeem(strings.TrimPrefix(r.URL.Path, AuthPrefix))
	if !ok {
		s.deny(w, r, gateCredential)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: session, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// redeem 用 key 换取新会话：key 必须与当前入口钥匙相等；命中后钥匙立即作废（不论是否过期），过期则不签发会话。
// 不匹配不会消耗钥匙，否则任何人乱猜一次就能让合法入口失效。
func (s *Server) redeem(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(s.key)) != 1 {
		return "", false
	}
	s.key = ""
	if !s.clock.Now().Before(s.keyExpiry) {
		return "", false
	}
	session := newSecret()
	s.sessions = append(s.sessions, session)
	if len(s.sessions) > maxSessions {
		s.sessions = s.sessions[len(s.sessions)-maxSessions:]
	}
	return session, true
}

// validSession 判断请求是否带有有效会话 Cookie（常量时间比较，对每个候选值与每个会话都完整比较）。
func (s *Server) validSession(r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	match := 0
	for _, c := range r.Cookies() {
		if c.Name != CookieName {
			continue
		}
		for _, session := range s.sessions {
			match |= subtle.ConstantTimeCompare([]byte(c.Value), []byte(session))
		}
	}
	return match == 1
}

// newSecret 返回 32 字节随机数的 Base64URL 编码（43 个字符）。crypto/rand 失败不可恢复，直接 panic，绝不退化为可预测的值。
func newSecret() string {
	b := make([]byte, secretBytes)
	if _, err := rand.Read(b); err != nil {
		panic("loopback: crypto/rand 失败: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

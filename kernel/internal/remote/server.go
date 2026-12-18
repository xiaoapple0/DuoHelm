package remote

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
	"github.com/xiaoapple0/duohelm/web"
)

// 远程 HTTP / HTTPS 服务封装（R3a-1）：同一个端口同源提供 web/ 静态前端、/pair/ 配对页与 /api/。
//
// Security.Guard（Host / noFramedAPI / Origin）包在整个路由外层，先于 ServeMux 的路径规范化重定向：
//
//	/pair/<token>   Auth.PairHandler                         配对确认页与兑换（还没有 Cookie）
//	/api/…          Security.Authenticate → serveAPI         Cookie 认证 → 角色裁决 → 二次验证 → 控制 API / 远程专用接口
//	其余（GET/HEAD）  静态文件                                  web.Files()，不含目录列表
//
// 所有响应都带 [ContentSecurityPolicy] 与其他安全响应头；非 TLS 且本地地址不是回环的请求一律 403。
// 本服务**不提供**任何修改 remote_settings、开关远程、生成配对链接、改设备角色的接口：它们只在本机回环控制 API 的
// RemoteAdminService（R3b）上，远程端口只挂 KernelService 与下面 [远程专用接口]（serverapi.go 的 ownRoutes 表，单测锁定其全部路径）。

// ContentSecurityPolicy 是静态前端与 /api/ 响应的内容安全策略：只允许同源脚本、样式与连接，禁止内联脚本与样式、插件对象、
// 被任何站点嵌入（frame-ancestors）与表单提交。配对页（pairhttp.go）自带更窄的策略，它的响应头优先。
const ContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; " +
	"object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

const (
	// HSTSValue 是非回环主机经 HTTPS 访问时的 Strict-Transport-Security 值（回环主机不发：HSTS 按主机名而不按端口生效，
	// 对 localhost 发出后会让同主机上的回环明文 ssh -L 访问被浏览器强制升级而失效）。
	HSTSValue = "max-age=31536000"
	// permissionsPolicy 关闭本前端用不到的浏览器能力；WebAuthn（publickey-credentials-*）保持默认的同源允许。
	permissionsPolicy = "camera=(), microphone=(), geolocation=(), payment=(), usb=(), serial=(), bluetooth=()"

	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 2 * time.Minute
	maxHeaderBytes    = 32 << 10
)

// SecretsUnlocker 是远程解锁密钥库接口依赖的最小能力，由 *[secrets.LockedStore] 满足。
type SecretsUnlocker interface {
	// Status 返回后端与是否锁定。
	Status() (backend secrets.Backend, locked bool)
	// Unlock 用口令解锁，接管并尽力清零 passphrase。
	Unlock(ctx context.Context, passphrase []byte) error
}

// ServerOptions 配置 [Server]。
type ServerOptions struct {
	// Store 读取设备与监听配置（会话信息）与写 remote.security 审计；不能为空。
	Store *Store
	// Auth 提供配对页与限速器；不能为空。
	Auth *Auth
	// Security 是请求安全中间件（Host / noFramedAPI / Origin / Cookie 认证）；不能为空，其 Auth 应与 Auth 相同。
	Security *Security
	// Reauth 核验与签发高危操作的授权令牌；不能为空。
	Reauth *Reauth
	// Passkeys 是路径 A（Passkey）二次验证流程；不能为空。
	Passkeys *Passkeys
	// API 是 R0 导出的 KernelService handler（api.NewServiceHandler 返回的 handler），APIPath 是它的路径前缀
	// （"/duohelm.kernel.v1.KernelService/"）。两者由 daemon 注入：本包因 archtest R17 不能导入 api。
	// 它们只会收到已通过认证、角色裁决与二次验证的请求，路径已去掉 /api 前缀。
	API     http.Handler
	APIPath string
	// Files 是静态前端；nil 取 web.Files()。
	Files fs.FS
	// Secrets 是可延迟解锁的密钥库；nil 表示没有（密钥库已在启动时打开，或后端不是口令文件），远程解锁接口返回 failed_precondition。
	Secrets SecretsUnlocker
	// TLS 是 [Server.Serve] 使用的服务端证书；nil 时只能监听回环地址（明文，回环 ssh -L 场景）。
	TLS *TLS
	// Logger 记录内部错误；nil 取 slog.Default()。日志不含 Cookie、令牌、确认码与口令。
	Logger *slog.Logger
}

// Server 是远程网页管理的 HTTP(S) 服务。[Server.Handler] 是完整的请求处理链，可直接交给 httptest；
// [Server.Serve] / [Server.Shutdown] 在监听器上运行它。可被多个 goroutine 并发使用。
type Server struct {
	store    *Store
	auth     *Auth
	sec      *Security
	reauth   *Reauth
	passkeys *Passkeys
	api      http.Handler
	apiPath  string
	secrets  SecretsUnlocker
	tls      *TLS
	log      *slog.Logger

	own           map[string]ownRoute
	unlockLimiter *Limiter
	handler       http.Handler
	srv           *http.Server
	// listenAddr 是 Serve 实际监听的地址（会话信息据此给出风险提示）；Serve 之前为空，回退到配置里的 listen_addr。
	listenAddr atomic.Pointer[string]
}

// NewServer 校验 opts 并构造 [Server]。
func NewServer(opts ServerOptions) (*Server, error) {
	switch {
	case opts.Store == nil:
		return nil, errors.New("remote: NewServer 的 Store 不能为空")
	case opts.Auth == nil:
		return nil, errors.New("remote: NewServer 的 Auth 不能为空")
	case opts.Security == nil:
		return nil, errors.New("remote: NewServer 的 Security 不能为空")
	case opts.Reauth == nil:
		return nil, errors.New("remote: NewServer 的 Reauth 不能为空")
	case opts.Passkeys == nil:
		return nil, errors.New("remote: NewServer 的 Passkeys 不能为空")
	case opts.API == nil:
		return nil, errors.New("remote: NewServer 的 API 不能为空")
	case !strings.HasPrefix(opts.APIPath, "/") || !strings.HasSuffix(opts.APIPath, "/") || len(opts.APIPath) < 3 || path.Clean(opts.APIPath)+"/" != opts.APIPath:
		return nil, fmt.Errorf("%w: APIPath %q 必须是以 / 开头并以 / 结尾的规范路径前缀", ErrInvalid, opts.APIPath)
	case strings.HasPrefix(OwnServicePrefix, opts.APIPath) || strings.HasPrefix(opts.APIPath, OwnServicePrefix):
		return nil, fmt.Errorf("%w: APIPath %q 与远程专用接口前缀冲突", ErrInvalid, opts.APIPath)
	}
	if opts.Files == nil {
		opts.Files = web.Files()
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	s := &Server{
		store: opts.Store, auth: opts.Auth, sec: opts.Security, reauth: opts.Reauth, passkeys: opts.Passkeys,
		api: opts.API, apiPath: opts.APIPath, secrets: opts.Secrets, tls: opts.TLS, log: opts.Logger,
	}
	s.own = s.ownRoutes()

	// 口令解锁用独立的限速器（与配对、二次验证分开）：二次验证成功（兑换确认码 / Passkey 断言）会清零所在来源的失败计数，
	// 共用同一个限速器时，每次换取令牌都会把错误口令的单来源计数重置，单来源阈值永远到不了。
	// 时钟与锁定审计（remote.auth_lockout）沿用 Auth 的。
	s.unlockLimiter = NewLimiter(opts.Auth.clock, LimiterConfig{OnLockout: opts.Auth.onLockout})

	// Guard 包在整个 mux 外层：ServeMux 对非规范路径（//api/x、/./pair/x）与缺尾斜杠的 /api 会先自行返回 301 / 307，
	// 放在 mux 内部的 Guard 就看不到这些请求，Host / noFramedAPI / Origin 校验会被绕过。
	mux := http.NewServeMux()
	mux.Handle(PairPathPrefix, s.auth.PairHandler())
	mux.Handle(APIPathPrefix+"/", s.sec.Authenticate(http.HandlerFunc(s.serveAPI)))
	mux.Handle("/", newStaticHandler(opts.Files))
	s.handler = secureHeaders(s.transportGuard(s.sec.Guard(mux)))
	s.srv = &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	return s, nil
}

// Handler 返回完整的请求处理链（安全响应头 → 传输检查 → 路由 → 安全中间件）。
func (s *Server) Handler() http.Handler { return s.handler }

// Serve 在 ln 上提供服务，直到 [Server.Shutdown] 或 [Server.Close]（此时返回 [http.ErrServerClosed]）。
// 监听地址先过 [CheckListen]：非回环地址必须配置了 TLS（[ServerOptions.TLS]），否则立即返回 [ErrTLSRequired]，不会调用 ln.Accept；
// 配置了 TLS 时对任何地址都只收 HTTPS。Serve 只能调用一次。
func (s *Server) Serve(ln net.Listener) error {
	mode := TLSMode("")
	if s.tls != nil {
		mode = s.tls.mode
	}
	addr := ln.Addr().String()
	if err := CheckListen(addr, mode); err != nil {
		return err
	}
	s.listenAddr.Store(&addr)
	if s.tls != nil {
		// srv.TLSConfig 为空时 net/http 仍会为 Serve 配置 h2（兼容 tls.NewListener 用法），所以 TLSConfig() 通告的 ALPN h2 真的可用；
		// TestServeAndShutdown 用 ForceAttemptHTTP2 客户端断言协商结果是 HTTP/2。
		ln = tls.NewListener(ln, s.tls.TLSConfig())
	}
	return s.srv.Serve(ln)
}

// Shutdown 优雅关闭：停止接受新连接并等待进行中的请求结束（长流不会自己结束，调用方应先取消 api 的 StreamContext，再带超时调用本方法）。
func (s *Server) Shutdown(ctx context.Context) error { return s.srv.Shutdown(ctx) }

// Close 立即关闭监听器与全部连接。
func (s *Server) Close() error { return s.srv.Close() }

// transportGuard 拒绝非 TLS 且本地地址不是回环的请求（纵深防御：Serve 已不允许这种监听，这里兜住直接使用 Handler 的误配置）。
func (s *Server) transportGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := checkTransport(r); err != nil {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// secureHeaders 给每个响应（含错误响应与被拒绝的请求）加上安全响应头。具体处理器可以用 Header().Set 覆盖其中的项
// （配对页的 CSP、静态文件的 Cache-Control）。它不包装 http.ResponseWriter，流式响应的 Flusher 不受影响。
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", ContentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", permissionsPolicy)
		h.Set("Cache-Control", "no-store")
		if r.TLS != nil && !loopbackHost(r.Host) {
			h.Set("Strict-Transport-Security", HSTSValue)
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackHost 判断 Host 头是否是回环（127.0.0.0/8、::1、localhost）；解析不了按非回环处理。
func loopbackHost(hostHeader string) bool {
	return hostAllowed(hostHeader, nil)
}

// ---- 静态文件 ----

// contentTypes 显式给出前端文件的 Content-Type：Go 的 mime 包在 Windows 上会读注册表，.js 可能被映射成 text/plain，
// 而浏览器对 ES 模块脚本强制检查 MIME 类型，所以不依赖宿主环境。
var contentTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".mjs":  "text/javascript; charset=utf-8",
	".json": "application/json; charset=utf-8",
	".svg":  "image/svg+xml",
	".png":  "image/png",
	".ico":  "image/x-icon",
}

// noListFS 让没有 index.html 的目录等同于不存在：http.FileServer 默认会列出目录内容。
type noListFS struct{ fs.FS }

func (f noListFS) Open(name string) (fs.File, error) {
	file, err := f.FS.Open(name)
	if err != nil {
		return nil, err
	}
	st, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if st.IsDir() {
		idx := path.Join(name, "index.html")
		if _, err := fs.Stat(f.FS, idx); err != nil {
			_ = file.Close()
			return nil, fs.ErrNotExist
		}
	}
	return file, nil
}

// newStaticHandler 只接受 GET / HEAD；静态文件不含任何机密，未配对的浏览器也要能加载它（配对失效提示页由前端渲染）。
func newStaticHandler(files fs.FS) http.Handler {
	fsrv := http.FileServerFS(noListFS{files})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if isAPIPath(r.URL.Path) { // 大小写等变体到这里：/API/x 之类不属于静态资源
			http.NotFound(w, r)
			return
		}
		if ct, ok := contentTypes[strings.ToLower(path.Ext(r.URL.Path))]; ok {
			w.Header().Set("Content-Type", ct)
		}
		w.Header().Set("Cache-Control", "no-cache") // 允许缓存但每次向服务端校验：前端随二进制升级
		fsrv.ServeHTTP(w, r)
	})
}

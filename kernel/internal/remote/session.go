package remote

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"time"
)

const (
	// CookieNameSecure 是 HTTPS 下的会话 Cookie 名：__Host- 前缀要求 Secure、Path=/ 且不带 Domain，浏览器因此拒绝同站子域覆盖它。
	CookieNameSecure = "__Host-duohelm_session"
	// CookieNamePlain 是回环明文 HTTP（如 ssh -L 转发）下的会话 Cookie 名：明文连接不能用 __Host- 前缀。
	CookieNamePlain = "duohelm_session"
	// SessionTokenBytes 是会话令牌的随机熵字节数。
	SessionTokenBytes = 32
	// DefaultSessionTTL 是会话 Cookie 的默认有效期：自设备配对时刻起算，到期后须重新配对。
	DefaultSessionTTL = 30 * 24 * time.Hour
	// PairPathPrefix 是配对确认页与兑换接口的路径前缀：GET/POST PairPathPrefix + <token>。
	PairPathPrefix = "/pair/"
)

var (
	// ErrUnauthenticated 表示请求没有携带有效的会话：没有 Cookie、Cookie 格式不对、不属于任何设备、设备已吊销或会话已过期。
	// 这几种情况对外不可区分（HTTP 401）；读库失败等内部错误不是它，调用方必须按 500 处理，绝不当作“已认证”或“未认证”。
	ErrUnauthenticated = errors.New("remote: 未认证")
	// ErrLocked 表示来源或全局处于临时锁定；用 errors.As 取 [*LockedError] 得到剩余时长。
	ErrLocked = errors.New("remote: 尝试过于频繁，已临时锁定")
	// ErrInsecureTransport 表示请求既不是 TLS、也不是回环上的明文连接：非回环明文永远不会发会话 Cookie。
	ErrInsecureTransport = errors.New("remote: 非回环地址不接受明文 HTTP")
)

// LockedError 是 [ErrLocked] 的具体类型，带剩余锁定时长。
type LockedError struct{ RetryAfter time.Duration }

func (e *LockedError) Error() string { return ErrLocked.Error() }
func (e *LockedError) Is(t error) bool {
	return t == ErrLocked
}

// AuthOptions 配置 [Auth]；零值字段取默认值。
type AuthOptions struct {
	SessionTTL time.Duration
	Limiter    LimiterConfig // OnLockout 由 [NewAuth] 接管（写 remote.auth_lockout 审计）
	Logger     *slog.Logger  // 审计写入失败等内部错误；nil 时取 slog.Default()。日志不含令牌、Cookie 与口令
}

// Auth 把一次性配对令牌、会话 Cookie 与防暴力限速串起来：兑换配对令牌签发设备会话，按 Cookie 认证请求。
// 它不判断 Origin / Host（由 [Security] 的前三步负责）与角色权限（[Authorize]）。可被多个 goroutine 并发使用。
type Auth struct {
	store    *Store
	clock    Clock
	pairings *Pairings
	limiter  *Limiter
	ttl      time.Duration
	log      *slog.Logger
	rand     io.Reader // 会话令牌随机源；测试可替换
	// lookup 按会话令牌哈希查设备并返回库里存的哈希；生产为 store.lookupByTokenHash，测试可替换以构造“查到的哈希与请求不符”。
	lookup func(ctx context.Context, tokenHash string) (Device, string, error)
}

// NewAuth 构造 Auth。store 不能为空；clock 为 nil 时使用 [SystemClock]。
func NewAuth(store *Store, clock Clock, opts AuthOptions) (*Auth, error) {
	if store == nil {
		return nil, errors.New("remote: NewAuth 的 Store 不能为空")
	}
	if clock == nil {
		clock = SystemClock
	}
	if opts.SessionTTL < 0 {
		return nil, fmt.Errorf("%w: 会话有效期不能为负", ErrInvalid)
	}
	if opts.SessionTTL == 0 {
		opts.SessionTTL = DefaultSessionTTL
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	a := &Auth{store: store, clock: clock, pairings: NewPairings(clock), ttl: opts.SessionTTL, log: opts.Logger, rand: rand.Reader, lookup: store.lookupByTokenHash}
	cfg := opts.Limiter
	cfg.OnLockout = a.onLockout
	a.limiter = NewLimiter(clock, cfg)
	return a, nil
}

// onLockout 写 remote.auth_lockout 审计。锁定已在内存里生效，审计失败只记日志，不撤销锁定。
func (a *Auth) onLockout(ev LockoutEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.store.RecordLockout(ctx, ev); err != nil {
		a.log.Error("远程认证锁定审计写入失败（锁定仍然生效）", "scope", ev.Scope, "error", err)
	}
}

// CreatePairing 为将要配对的设备签发一次性令牌（见 [Pairings.Create]）。
func (a *Auth) CreatePairing(name string, role Role, ttl time.Duration) (PairTicket, error) {
	return a.pairings.Create(name, role, ttl)
}

// PreviewPairing 只读地检查令牌（不消费），供确认页使用。无效返回 [ErrPairInvalid]。
func (a *Auth) PreviewPairing(token string) (PairInfo, error) { return a.pairings.Peek(token) }

// Session 是成功兑换配对令牌的结果。CookieValue 是唯一一次能拿到的会话令牌明文（库里只有它的哈希）。
type Session struct {
	Device      Device
	CookieValue string
	Expires     time.Time
}

// Redeem 兑换配对令牌：来源被锁定返回 [ErrLocked]（不消费令牌）；令牌无效返回 [ErrPairInvalid] 并计一次失败；
// 有效则消费令牌（单次）、生成 32 字节随机会话令牌、经 [Store.Pair] 同事务写库与 remote.pair 审计并清掉来源的失败计数。
// 令牌先消费后写库：写库失败时令牌已作废，须重新生成（Fail-Closed，不会因重试而让令牌被复用）。
// remoteAddr 是请求的 RemoteAddr，只用于限速分桶与审计。
func (a *Auth) Redeem(ctx context.Context, token, remoteAddr string) (Session, error) {
	src := SourceKey(remoteAddr)
	if wait, locked := a.limiter.Check(src); locked {
		return Session{}, &LockedError{RetryAfter: wait}
	}
	info, err := a.pairings.consume(token)
	if err != nil {
		a.limiter.Fail(src)
		return Session{}, err
	}
	var raw [SessionTokenBytes]byte
	if _, err := io.ReadFull(a.rand, raw[:]); err != nil {
		return Session{}, fmt.Errorf("remote: 生成会话令牌: %w", err)
	}
	dev, err := a.store.Pair(ctx, Origin{Actor: "user", Client: "web", RemoteAddr: remoteAddrForAudit(remoteAddr)},
		PairParams{Name: info.Name, Role: info.Role, SessionTokenHash: SessionTokenHash(raw[:])})
	if err != nil {
		return Session{}, err
	}
	a.limiter.Succeed(src)
	return Session{Device: dev, CookieValue: base64.RawURLEncoding.EncodeToString(raw[:]), Expires: time.Unix(0, dev.CreatedAtNs).Add(a.ttl)}, nil
}

// remoteAddrForAudit 返回写进审计的来源：只取 IP（去掉端口），无法解析时留空（审计的 remote_addr 可空）。
func remoteAddrForAudit(remoteAddr string) string {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	return ip.Unmap().String()
}

// Authenticate 按会话 Cookie 认证请求并返回设备。没有有效会话返回 [ErrUnauthenticated]；吊销是立即生效的（每次都查库），
// 设备吊销后原 Cookie 的下一次请求就是 401。传输不安全（非 TLS 且本地监听地址不是回环）返回 [ErrInsecureTransport]。
// 其他错误（读库失败、行不合法）原样返回，调用方按 500 处理。
func (a *Auth) Authenticate(r *http.Request) (Device, error) {
	if err := checkTransport(r); err != nil {
		return Device{}, err
	}
	// 只认当前传输对应的那个 Cookie 名：HTTPS 只认 __Host- 版本，明文只认普通版本；同名 Cookie 出现多个时拒绝（可能是被覆盖/投毒）。
	var value string
	count := 0
	name := cookieName(r.TLS != nil)
	for _, c := range r.Cookies() {
		if c.Name == name {
			count++
			value = c.Value
		}
	}
	if count != 1 {
		return Device{}, ErrUnauthenticated
	}
	if !validBase64URLToken(value, PairTokenLen) {
		return Device{}, ErrUnauthenticated
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(raw) != SessionTokenBytes {
		return Device{}, ErrUnauthenticated
	}
	want := SessionTokenHash(raw)
	dev, stored, err := a.lookup(r.Context(), want)
	switch {
	case errors.Is(err, ErrDeviceNotFound):
		return Device{}, ErrUnauthenticated
	case err != nil:
		return Device{}, err
	case subtle.ConstantTimeCompare([]byte(stored), []byte(want)) != 1:
		// 纵深防御：库按哈希等值查出的行，其哈希必然相同；这里再用常量时间比较核对一次，不让“查到的不是这个哈希”的行通过认证。
		return Device{}, ErrUnauthenticated
	case dev.Revoked():
		return Device{}, ErrUnauthenticated
	}
	if !a.clock.Now().Before(time.Unix(0, dev.CreatedAtNs).Add(a.ttl)) {
		return Device{}, ErrUnauthenticated
	}
	return dev, nil
}

func cookieName(secure bool) string {
	if secure {
		return CookieNameSecure
	}
	return CookieNamePlain
}

// NewCookie 构造设备会话 Cookie：HttpOnly、SameSite=Strict、Path=/、不带 Domain；HTTPS（secure）下名为 __Host-duohelm_session 并带 Secure，
// 回环明文下名为 duohelm_session 且不带 Secure。
func (a *Auth) NewCookie(s Session, secure bool) *http.Cookie {
	maxAge := int(s.Expires.Sub(a.clock.Now()) / time.Second)
	if maxAge < 1 {
		maxAge = 1
	}
	return &http.Cookie{
		Name: cookieName(secure), Value: s.CookieValue, Path: "/",
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode,
		MaxAge: maxAge, Expires: s.Expires,
	}
}

// checkTransport 要求请求是 TLS，或者是本地监听地址为回环的明文连接（ssh -L 场景）。本地地址缺失或不是回环的明文请求一律拒绝：
// 非回环地址在配置层就不允许没有 TLS（[CheckListen]），这里是对“误配置或绕过”的纵深防御，保证会话 Cookie 从不经非回环明文传输。
func checkTransport(r *http.Request) error {
	if r.TLS != nil {
		return nil
	}
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && addr != nil {
		if ap, err := netip.ParseAddrPort(addr.String()); err == nil && ap.Addr().Unmap().IsLoopback() {
			return nil
		}
	}
	return ErrInsecureTransport
}

// Limiter 返回 Auth 使用的限速器，供二次验证（[NewReauth]）共用：配对令牌兑换与确认码核销的失败计入同一组来源桶与全局桶，
// 锁定同样写 remote.auth_lockout 审计。
func (a *Auth) Limiter() *Limiter { return a.limiter }

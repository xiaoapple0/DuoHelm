package remote

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// 高危操作二次验证（R2b-1）：本文件是“授权令牌框架”与“路径 B：本机一次性确认码”。
//
// 流程：二次验证通过（路径 A 的 Passkey 断言由 [Passkeys.FinishAssertion] 完成，路径 B 的确认码在 [Reauth.RedeemConfirmCode] 核销）后签发一个短期、单次、
// 绑定 device_id 与目标动作（完整方法名，如 "/duohelm.kernel.v1.KernelService/Resume"）的授权令牌；[Authorize] 返回 requireReauth 的方法，
// 调用方必须在放行前用 [Reauth.Consume] 核验并消费该令牌。

const (
	// ReauthTokenBytes 是授权令牌的随机熵字节数；ReauthTokenLen 是它 base64url（无填充）编码后的字符数。
	ReauthTokenBytes = 32
	ReauthTokenLen   = 43
	// DefaultReauthTokenTTL 是授权令牌默认有效期；MaxReauthTokenTTL 是调用方可以要求的上限。
	DefaultReauthTokenTTL = 60 * time.Second
	MaxReauthTokenTTL     = 5 * time.Minute
	// MaxPendingReauthTokens 是同时有效（未使用且未过期）的授权令牌数上限，防止内存无界增长。
	MaxPendingReauthTokens = 256

	// ConfirmCodeLen 是一次性确认码的字符数；字符集 [ConfirmCodeAlphabet] 有 32 个字符，所以熵为 8 × 5 = 40 位。
	ConfirmCodeLen = 8
	// ConfirmCodeAlphabet 是 Crockford Base32 字符集（去掉易混淆的 I、L、O、U）。长度 32 整除 256，按字节取低 5 位没有模偏差。
	ConfirmCodeAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	// DefaultConfirmCodeTTL 是确认码默认有效期；MaxConfirmCodeTTL 是调用方可以要求的上限。
	DefaultConfirmCodeTTL = 2 * time.Minute
	MaxConfirmCodeTTL     = 10 * time.Minute
	// MaxPendingConfirmCodes 是同时有效的确认码数上限：未核销的码越少，被猜中的机会越小。
	MaxPendingConfirmCodes = 8
)

// ReauthMethod 是二次验证所用的路径，写进授权令牌，审计的 reauth_method 取这个值。
type ReauthMethod string

const (
	// ReauthMethodPasskey 是路径 A：Passkey（WebAuthn）断言。
	ReauthMethodPasskey ReauthMethod = "passkey"
	// ReauthMethodConfirmCode 是路径 B：本机一次性确认码。
	ReauthMethodConfirmCode ReauthMethod = "confirm_code"
)

var (
	// ErrReauthInvalid 表示授权令牌缺失、格式不对、不存在、已过期、已使用或不属于该设备 / 该动作；这几种情况对外不可区分。
	// 令牌与动作或设备不匹配时令牌同时被作废（拿着令牌换动作试探的人只有一次机会）。
	ErrReauthInvalid = errors.New("remote: 二次验证令牌无效、已过期或已使用")
	// ErrConfirmCodeInvalid 表示确认码格式不对、不存在、已过期或已使用；这几种情况对外不可区分。
	ErrConfirmCodeInvalid = errors.New("remote: 确认码无效、已过期或已使用")
	// ErrTooManyConfirmCodes 表示同时有效的确认码已达 [MaxPendingConfirmCodes]。
	ErrTooManyConfirmCodes = errors.New("remote: 未核销的确认码过多")
	// ErrTooManyReauthTokens 表示同时有效的授权令牌已达 [MaxPendingReauthTokens]。
	ErrTooManyReauthTokens = errors.New("remote: 未使用的二次验证令牌过多")
)

const redacted = "[REDACTED]"

// ReauthToken 是签发结果。Value 是唯一一次能拿到的明文，只应交给发起二次验证的那个远程设备，不得写日志、审计或错误；
// 格式化（%v / %+v / %#v / %s）与 slog 都只输出 [REDACTED]。
type ReauthToken struct {
	Value     string
	ExpiresAt time.Time
}

func (ReauthToken) String() string               { return "ReauthToken(" + redacted + ")" }
func (ReauthToken) GoString() string             { return "remote.ReauthToken(" + redacted + ")" }
func (ReauthToken) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (t ReauthToken) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, t.String()) }

// ConfirmCode 是 [Reauth.CreateConfirmCode] 的结果。Code 是唯一一次能拿到的明文，只应交给本机调用方（CLI 输出给管理员），
// 不得写日志、审计或错误；格式化与 slog 都只输出 [REDACTED]。
type ConfirmCode struct {
	Code      string
	ExpiresAt time.Time
}

func (ConfirmCode) String() string               { return "ConfirmCode(" + redacted + ")" }
func (ConfirmCode) GoString() string             { return "remote.ConfirmCode(" + redacted + ")" }
func (ConfirmCode) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (c ConfirmCode) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, c.String()) }

// ReauthGrant 是 [Reauth.Consume] 成功的结果：二次验证用的是哪条路径；路径 A 另带 Passkey 的 cred_id（调用方交给 [Security.WithReauthCredID]），
// 路径 B 的 CredID 为空。
type ReauthGrant struct {
	Method ReauthMethod
	CredID string
}

type pendingToken struct {
	deviceID string
	action   string
	method   ReauthMethod
	credID   string
	expires  time.Time
}

type pendingCode struct{ expires time.Time }

// Reauth 在内存里维护高危操作的授权令牌与本机一次性确认码：都不落盘（重启即全部失效），内存里只保存 SHA-256，不保存明文；
// 令牌与确认码都是单次使用；时间只经注入的 [Clock] 读取；确认码核销失败计入 [Limiter]。可被多个 goroutine 并发使用。
//
// 本类型不写审计也不写日志：令牌签发 / 确认码生成的审计由调用方（[Passkeys] 的 Passkey 流程、R3b 的本机 RemoteAdminService）负责，
// 限速锁定的审计由 [Limiter] 的 OnLockout 负责。
type Reauth struct {
	clock   Clock
	limiter *Limiter
	rand    io.Reader // 令牌与确认码的随机源；测试可替换

	mu     sync.Mutex
	tokens map[[sha256.Size]byte]pendingToken
	codes  map[[sha256.Size]byte]pendingCode
}

// NewReauth 构造 Reauth。clock 为 nil 时使用 [SystemClock]；limiter 是确认码核销失败所计入的限速器，
// 通常传 [Auth.Limiter] 的返回值，使配对与二次验证共用同一组来源桶与全局桶；为 nil 时使用默认参数的私有限速器。
func NewReauth(clock Clock, limiter *Limiter) *Reauth {
	if clock == nil {
		clock = SystemClock
	}
	if limiter == nil {
		limiter = NewLimiter(clock, LimiterConfig{})
	}
	return &Reauth{
		clock: clock, limiter: limiter, rand: rand.Reader,
		tokens: map[[sha256.Size]byte]pendingToken{}, codes: map[[sha256.Size]byte]pendingCode{},
	}
}

// CreateConfirmCode 生成一个 8 位高熵一次性确认码（供本机 RemoteAdminService 展示给管理员）。ttl 为 0 取 [DefaultConfirmCodeTTL]，
// 必须在 (0, MaxConfirmCodeTTL] 内，否则返回 [ErrInvalid]。有效的确认码达到 [MaxPendingConfirmCodes]（先清掉已过期的）返回 [ErrTooManyConfirmCodes]。
func (r *Reauth) CreateConfirmCode(ttl time.Duration) (ConfirmCode, error) {
	if ttl == 0 {
		ttl = DefaultConfirmCodeTTL
	}
	if ttl < 0 || ttl > MaxConfirmCodeTTL {
		return ConfirmCode{}, fmt.Errorf("%w: 确认码有效期必须在 (0, %s] 内", ErrInvalid, MaxConfirmCodeTTL)
	}
	var raw [ConfirmCodeLen]byte
	if _, err := io.ReadFull(r.rand, raw[:]); err != nil {
		return ConfirmCode{}, fmt.Errorf("remote: 生成确认码: %w", err)
	}
	var b strings.Builder
	for _, c := range raw {
		b.WriteByte(ConfirmCodeAlphabet[c&31])
	}
	code := b.String()
	now := r.clock.Now()
	c := ConfirmCode{Code: code, ExpiresAt: now.Add(ttl)}

	r.mu.Lock()
	defer r.mu.Unlock()
	for k, e := range r.codes {
		if !now.Before(e.expires) {
			delete(r.codes, k)
		}
	}
	if len(r.codes) >= MaxPendingConfirmCodes {
		return ConfirmCode{}, ErrTooManyConfirmCodes
	}
	key := sha256.Sum256([]byte(code))
	if _, dup := r.codes[key]; dup { // 40 位熵下撞码几乎不可能；撞上就拒绝，让调用方重试，而不是静默复用同一个码
		return ConfirmCode{}, errors.New("remote: 生成确认码: 随机码冲突，请重试")
	}
	r.codes[key] = pendingCode{expires: c.ExpiresAt}
	return c, nil
}

// normalizeConfirmCode 去掉管理员手抄时常带的空格与连字符并转大写，再逐字节校验长度与字符集；格式不合法返回 false。
func normalizeConfirmCode(s string) (string, bool) {
	if len(s) > 4*ConfirmCodeLen { // 先限长，避免对超长输入做无谓处理
		return "", false
	}
	s = strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(s))
	if len(s) != ConfirmCodeLen {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(ConfirmCodeAlphabet, s[i]) < 0 {
			return "", false
		}
	}
	return s, true
}

// RedeemConfirmCode 核销本机确认码并换取授权令牌（路径 B）：
//
//   - remoteAddr 是请求的 RemoteAddr，只用于限速分桶；来源或全局被锁定返回 [ErrLocked]（[LockedError]），确认码不被消费也不计失败；
//   - deviceID 与 action 绑定到签发的令牌上：deviceID 须是 [DeviceIDLen] 位小写十六进制，action 须是 [Authorize] 登记为高危（requireReauth）的完整方法名，
//     否则返回 [ErrInvalid]（尚未碰确认码，不计失败）；
//   - 确认码格式不对、不存在、已过期或已使用返回 [ErrConfirmCodeInvalid] 并计一次失败，这些情况对外不可区分；
//   - 成功则确认码立即作废（单次）、清掉该来源的失败计数，返回授权令牌。令牌数已满时返回 [ErrTooManyReauthTokens]，确认码保留。
func (r *Reauth) RedeemConfirmCode(code, remoteAddr, deviceID, action string) (ReauthToken, error) {
	if err := validateBinding(deviceID, action); err != nil {
		return ReauthToken{}, err
	}
	src := SourceKey(remoteAddr)
	if wait, locked := r.limiter.Check(src); locked {
		return ReauthToken{}, &LockedError{RetryAfter: wait}
	}
	norm, ok := normalizeConfirmCode(code)
	if !ok {
		r.limiter.Fail(src)
		return ReauthToken{}, ErrConfirmCodeInvalid
	}
	key := sha256.Sum256([]byte(norm))
	now := r.clock.Now()

	r.mu.Lock()
	e, found := r.codes[key]
	if found && !now.Before(e.expires) { // 过期的码顺手清掉
		delete(r.codes, key)
		found = false
	}
	if !found {
		r.mu.Unlock()
		r.limiter.Fail(src)
		return ReauthToken{}, ErrConfirmCodeInvalid
	}
	tok, err := r.issueLocked(now, deviceID, action, ReauthMethodConfirmCode, "", 0)
	if err != nil { // 令牌签发失败时保留确认码：没有被使用
		r.mu.Unlock()
		return ReauthToken{}, err
	}
	delete(r.codes, key)
	r.mu.Unlock()
	r.limiter.Succeed(src)
	return tok, nil
}

// IssueToken 在二次验证通过后签发授权令牌（路径 A 的 Passkey 流程在断言验证成功后调用；路径 B 经 [Reauth.RedeemConfirmCode] 内部签发）。
// ttl 为 0 取 [DefaultReauthTokenTTL]，必须在 (0, MaxReauthTokenTTL] 内；deviceID、action 的要求同 [Reauth.RedeemConfirmCode]；
// method 为 [ReauthMethodPasskey] 时 credID 必填（合法的 Passkey 凭据 ID），为 [ReauthMethodConfirmCode] 时 credID 必须为空。不满足返回 [ErrInvalid]。
// 同一 (设备, 动作) 再次签发会使上一枚尚未使用的令牌作废。有效令牌达到 [MaxPendingReauthTokens]（先清掉已过期的）返回 [ErrTooManyReauthTokens]。
func (r *Reauth) IssueToken(deviceID, action string, method ReauthMethod, credID string, ttl time.Duration) (ReauthToken, error) {
	if err := validateBinding(deviceID, action); err != nil {
		return ReauthToken{}, err
	}
	switch method {
	case ReauthMethodPasskey:
		if err := validateCredID(credID); err != nil {
			return ReauthToken{}, err
		}
	case ReauthMethodConfirmCode:
		if credID != "" {
			return ReauthToken{}, fmt.Errorf("%w: 确认码路径不带 cred_id", ErrInvalid)
		}
	default:
		return ReauthToken{}, fmt.Errorf("%w: 未知二次验证方式 %q", ErrInvalid, string(method))
	}
	now := r.clock.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.issueLocked(now, deviceID, action, method, credID, ttl)
}

// issueLocked 在持有 r.mu 时签发令牌；参数已由调用方校验（ttl 在这里校验）。
func (r *Reauth) issueLocked(now time.Time, deviceID, action string, method ReauthMethod, credID string, ttl time.Duration) (ReauthToken, error) {
	if ttl == 0 {
		ttl = DefaultReauthTokenTTL
	}
	if ttl < 0 || ttl > MaxReauthTokenTTL {
		return ReauthToken{}, fmt.Errorf("%w: 二次验证令牌有效期必须在 (0, %s] 内", ErrInvalid, MaxReauthTokenTTL)
	}
	var raw [ReauthTokenBytes]byte
	if _, err := io.ReadFull(r.rand, raw[:]); err != nil {
		return ReauthToken{}, fmt.Errorf("remote: 生成二次验证令牌: %w", err)
	}
	value := base64.RawURLEncoding.EncodeToString(raw[:])
	for k, e := range r.tokens {
		if !now.Before(e.expires) || (e.deviceID == deviceID && e.action == action) {
			delete(r.tokens, k)
		}
	}
	if len(r.tokens) >= MaxPendingReauthTokens {
		return ReauthToken{}, ErrTooManyReauthTokens
	}
	t := ReauthToken{Value: value, ExpiresAt: now.Add(ttl)}
	r.tokens[sha256.Sum256([]byte(value))] = pendingToken{deviceID: deviceID, action: action, method: method, credID: credID, expires: t.ExpiresAt}
	return t, nil
}

// Consume 核验并消费授权令牌：令牌必须格式合法、存在、未过期，且绑定的 device_id 与 action 与参数完全相等。
// 通过则令牌立即作废（同一令牌并发消费至多一个成功）并返回 [ReauthGrant]；任何失败都返回 [ErrReauthInvalid]，且这些情况对外不可区分。
// 令牌存在但绑定的设备或动作不符时，令牌同样被作废（不能拿同一枚令牌依次试探别的动作）。
// 调用方（[Server]，R3a-1）只在 [Authorize] 返回 requireReauth 时调用，令牌来自请求头，deviceID 来自 [Auth.Authenticate] 认证出的设备，action 是请求的完整方法名。
func (r *Reauth) Consume(token, deviceID, action string) (ReauthGrant, error) {
	if !validBase64URLToken(token, ReauthTokenLen) {
		return ReauthGrant{}, ErrReauthInvalid
	}
	key := sha256.Sum256([]byte(token))
	now := r.clock.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.tokens[key]
	if !ok {
		return ReauthGrant{}, ErrReauthInvalid
	}
	delete(r.tokens, key) // 不论后续核验是否通过，令牌都只有这一次机会
	if !now.Before(e.expires) {
		return ReauthGrant{}, ErrReauthInvalid
	}
	if subtle.ConstantTimeCompare([]byte(e.deviceID), []byte(deviceID)) != 1 || subtle.ConstantTimeCompare([]byte(e.action), []byte(action)) != 1 {
		return ReauthGrant{}, ErrReauthInvalid
	}
	return ReauthGrant{Method: e.method, CredID: e.credID}, nil
}

// validateBinding 校验令牌绑定的 device_id 与动作：动作必须是 [Authorize] 要求二次验证的方法，没有登记或不是高危的方法没有签发令牌的意义。
func validateBinding(deviceID, action string) error {
	if !validHex(deviceID, DeviceIDLen) {
		return fmt.Errorf("%w: device_id 必须是 %d 位小写十六进制", ErrInvalid, DeviceIDLen)
	}
	if r, ok := rules[action]; !ok || !r.reauth {
		return fmt.Errorf("%w: 动作不是需要二次验证的方法", ErrInvalid)
	}
	return nil
}

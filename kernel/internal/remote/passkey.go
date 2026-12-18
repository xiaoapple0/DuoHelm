package remote

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Passkey（WebAuthn）二次验证流程（Issue #86 R2b-2b，路径 A）。本文件把 R2b-2a 的纯函数原语（[VerifyRegistration]、[VerifyAssertion]）
// 接成完整流程：
//
//   - 来源校验：只有 HTTPS + 非 IP 域名才能用 Passkey（[CheckPasskeyOrigin]），纯 IP（含 Tailscale IP）返回结构化的
//     [*PasskeyUnavailableError]，引导改用本机确认码；
//   - 挑战：32 字节随机数，保存在内存，按 (设备, 种类, 动作) 唯一、单次使用、默认 2 分钟过期（时间经注入的 [Clock]）；
//     任何一次完成请求（不论成败）都会消耗挑战，所以过期与重放的请求一律被拒；
//   - 注册：仅 admin 设备为自身登记，只存 COSE 公钥与凭据 ID（[Store.RegisterPasskey]）；
//   - 断言：校验通过后按 sign_count 规则（[SignCountOK]、[Store.AdvancePasskeySignCount]）更新计数，再经 [Reauth.IssueToken]
//     签发绑定 (设备, 动作) 的授权令牌；
//   - 失败（挑战无效、验签不过、sign_count 回退等）写 remote.security 审计并计入 [Limiter]。

const (
	// DefaultPasskeyChallengeTTL 是 Passkey 挑战默认有效期；MaxPasskeyChallengeTTL 是调用方可以要求的上限。
	DefaultPasskeyChallengeTTL = 2 * time.Minute
	MaxPasskeyChallengeTTL     = 10 * time.Minute
	// PasskeyChallengeBytes 是挑战的随机字节数。
	PasskeyChallengeBytes = 32
	// MaxPendingPasskeyChallenges 是同时有效的挑战数上限，防止内存无界增长。
	MaxPendingPasskeyChallenges = 256
)

// [PasskeyUnavailableError.Code] 的取值：为什么当前访问方式不能用 Passkey。
const (
	PasskeyReasonInsecureTransport = "insecure_transport" // 不是 HTTPS
	PasskeyReasonIPHost            = "ip_host"            // 用 IP 地址（含 Tailscale / 局域网 IP）访问，WebAuthn 不接受 IP 作为 RP ID
	PasskeyReasonInvalidHost       = "invalid_host"       // Host 头缺失或不合法
)

var (
	// ErrPasskeyUnavailable 表示当前访问方式不支持 Passkey；用 errors.As 取 [*PasskeyUnavailableError] 得到原因代码与引导文案。
	ErrPasskeyUnavailable = errors.New("remote: 当前访问方式不支持 Passkey")
	// ErrPasskeyChallengeInvalid 表示没有对应的挑战、挑战已过期或已使用，或来源与签发挑战时不同；这几种情况对外不可区分。
	ErrPasskeyChallengeInvalid = errors.New("remote: Passkey 挑战无效、已过期或已使用")
	// ErrPasskeyInvalid 表示 Passkey 注册或断言校验未通过（凭据不存在、不属于该设备或该域名、已失效、签名或数据不符）。
	// 底层原因（如 [ErrWebAuthnSignature]）也能用 errors.Is 判断；这几种情况不向调用方细分到可被探测的程度。
	ErrPasskeyInvalid = errors.New("remote: Passkey 校验未通过")
	// ErrNoPasskey 表示该设备在当前域名下没有有效的 Passkey，应改用本机确认码或先绑定 Passkey。
	ErrNoPasskey = errors.New("remote: 该设备在当前域名下没有已登记的 Passkey")
	// ErrTooManyPasskeyChallenges 表示同时有效的挑战已达 [MaxPendingPasskeyChallenges]。
	ErrTooManyPasskeyChallenges = errors.New("remote: 未完成的 Passkey 挑战过多")
)

// PasskeyUnavailableError 是 [ErrPasskeyUnavailable] 的具体类型：结构化地说明原因并引导用户走路径 B（本机确认码）。
type PasskeyUnavailableError struct {
	Code string // PasskeyReason* 之一
	Hint string // 面向用户的中文引导文案
}

func (e *PasskeyUnavailableError) Error() string {
	return ErrPasskeyUnavailable.Error() + "：" + e.Hint
}
func (e *PasskeyUnavailableError) Is(t error) bool {
	return t == ErrPasskeyUnavailable
}

const confirmCodeHint = "请在本机执行 duohelm remote confirm-code 生成一次性确认码，用确认码完成二次验证。"

// PasskeyOrigin 是 WebAuthn 的 RP ID 与 origin，由请求的 Host 推出。
type PasskeyOrigin struct {
	RPID   string // 主机名（小写、无端口）
	Origin string // https://<host[:port]>
}

// CheckPasskeyOrigin 判断请求能否使用 Passkey：必须是 HTTPS（secure 为请求是否经 TLS），且 Host 是非 IP 的域名
// （WebAuthn 规范不接受 IP 作为 RP ID；IPv4 / IPv6 字面量以及 127.1、0x7f.1 一类浏览器会按 IP 解析的写法一律视为 IP）。
// 不满足返回 [*PasskeyUnavailableError]（errors.Is(err, [ErrPasskeyUnavailable])），引导使用本机确认码。
func CheckPasskeyOrigin(secure bool, host string) (PasskeyOrigin, error) {
	if !secure {
		return PasskeyOrigin{}, &PasskeyUnavailableError{
			Code: PasskeyReasonInsecureTransport,
			Hint: "Passkey 只能在 HTTPS 下使用。" + confirmCodeHint,
		}
	}
	h, _, ok := splitHost(strings.ToLower(host))
	if !ok {
		return PasskeyOrigin{}, &PasskeyUnavailableError{
			Code: PasskeyReasonInvalidHost,
			Hint: "无法从请求的 Host 得到合法域名。" + confirmCodeHint,
		}
	}
	if _, err := netip.ParseAddr(h); err == nil || numericLastLabel(h) {
		return PasskeyOrigin{}, &PasskeyUnavailableError{
			Code: PasskeyReasonIPHost,
			Hint: "WebAuthn 不支持用 IP 地址访问（RP ID 必须是域名，如 Tailscale MagicDNS 域名）。" + confirmCodeHint,
		}
	}
	host = strings.ToLower(host)
	rp, _, _ := strings.Cut(host, ":")
	return PasskeyOrigin{RPID: rp, Origin: "https://" + host}, nil
}

// numericLastLabel 报告主机名最后一个标签是否全为数字或 0x 十六进制：浏览器的 URL 解析把这类主机名当 IPv4 地址处理。
func numericLastLabel(h string) bool {
	last := h[strings.LastIndexByte(h, '.')+1:]
	if last == "" {
		return false
	}
	digits := true
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			digits = false
			break
		}
	}
	if digits {
		return true
	}
	if strings.HasPrefix(last, "0x") && len(last) > 2 {
		for i := 2; i < len(last); i++ {
			c := last[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
		return true
	}
	return false
}

// PasskeyRequest 描述发起 Passkey 请求的已认证设备与请求来源。DeviceID 必须来自 [Auth.Authenticate] 认证出的设备
// （不是请求体里的字段）；Secure 是请求是否经 TLS（r.TLS != nil）；Host 是 r.Host；RemoteAddr 是 r.RemoteAddr，用于限速分桶与审计。
type PasskeyRequest struct {
	DeviceID   string
	Secure     bool
	Host       string
	RemoteAddr string
}

// RegistrationOptions 是注册开始的结果，供前端调用 navigator.credentials.create。
type RegistrationOptions struct {
	Challenge      string // base64url（无填充）
	RPID           string
	Origin         string
	UserID         string // 设备 device_id
	UserName       string // 设备名称
	ExcludeCredIDs []string
	ExpiresAt      time.Time
}

// AssertionOptions 是断言开始的结果，供前端调用 navigator.credentials.get。
type AssertionOptions struct {
	Challenge    string // base64url（无填充）
	RPID         string
	Action       string
	AllowCredIDs []string
	ExpiresAt    time.Time
}

// PasskeyOptions 配置 [Passkeys]；零值字段取默认值。
type PasskeyOptions struct {
	ChallengeTTL time.Duration // 0 取 [DefaultPasskeyChallengeTTL]，必须在 (0, MaxPasskeyChallengeTTL] 内
	TokenTTL     time.Duration // 授权令牌有效期；0 取 [DefaultReauthTokenTTL]
	// Limiter 是完成请求失败所计入的限速器；nil 时与 [Reauth] 共用同一个。
	Limiter *Limiter
	Logger  *slog.Logger // 审计写入失败等内部错误；nil 时取 slog.Default()。日志不含挑战、签名与令牌
	// Rand 是挑战的随机源；nil 取 crypto/rand。测试可替换。
	Rand io.Reader
}

type challengeKind string

const (
	kindRegister challengeKind = "register"
	kindAssert   challengeKind = "assert"
)

type challengeKey struct {
	deviceID string
	kind     challengeKind
	action   string // 仅断言
}

type pendingChallenge struct {
	challenge []byte
	po        PasskeyOrigin
	expires   time.Time
}

// Passkeys 是 Passkey 二次验证流程的服务。不落盘（挑战只在内存，重启即失效），可被多个 goroutine 并发使用。
// 它自己不接 HTTP：[Server]（R3a-1）把请求体解码后调用这些方法。
type Passkeys struct {
	store   *Store
	reauth  *Reauth
	clock   Clock
	limiter *Limiter
	ttl     time.Duration
	tokTTL  time.Duration
	log     *slog.Logger
	rand    io.Reader

	mu      sync.Mutex
	pending map[challengeKey]pendingChallenge
}

// NewPasskeys 构造 [Passkeys]。store 与 reauth 不能为空；clock 为 nil 时使用 [SystemClock]。
func NewPasskeys(s *Store, r *Reauth, clock Clock, opts PasskeyOptions) (*Passkeys, error) {
	if s == nil || r == nil {
		return nil, errors.New("remote: NewPasskeys 的 Store 与 Reauth 不能为空")
	}
	if clock == nil {
		clock = SystemClock
	}
	if opts.ChallengeTTL == 0 {
		opts.ChallengeTTL = DefaultPasskeyChallengeTTL
	}
	if opts.ChallengeTTL < 0 || opts.ChallengeTTL > MaxPasskeyChallengeTTL {
		return nil, fmt.Errorf("%w: Passkey 挑战有效期必须在 (0, %s] 内", ErrInvalid, MaxPasskeyChallengeTTL)
	}
	if opts.TokenTTL < 0 || opts.TokenTTL > MaxReauthTokenTTL {
		return nil, fmt.Errorf("%w: Passkey 授权令牌有效期必须在 [0, %s] 内", ErrInvalid, MaxReauthTokenTTL)
	}
	if opts.Limiter == nil {
		opts.Limiter = r.limiter
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Rand == nil {
		opts.Rand = rand.Reader
	}
	return &Passkeys{
		store: s, reauth: r, clock: clock, limiter: opts.Limiter, ttl: opts.ChallengeTTL, tokTTL: opts.TokenTTL,
		log: opts.Logger, rand: opts.Rand, pending: map[challengeKey]pendingChallenge{},
	}, nil
}

// ---- 挑战 ----

// issue 为 key 签发新挑战（替换同 key 的旧挑战）。
func (p *Passkeys) issue(key challengeKey, po PasskeyOrigin) (challenge []byte, expires time.Time, err error) {
	raw := make([]byte, PasskeyChallengeBytes)
	if _, err := io.ReadFull(p.rand, raw); err != nil {
		return nil, time.Time{}, fmt.Errorf("remote: 生成 Passkey 挑战: %w", err)
	}
	now := p.clock.Now()
	expires = now.Add(p.ttl)
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, e := range p.pending {
		if !now.Before(e.expires) {
			delete(p.pending, k)
		}
	}
	if _, replacing := p.pending[key]; !replacing && len(p.pending) >= MaxPendingPasskeyChallenges {
		return nil, time.Time{}, ErrTooManyPasskeyChallenges
	}
	p.pending[key] = pendingChallenge{challenge: raw, po: po, expires: expires}
	return raw, expires, nil
}

// consume 取出并删除 key 的挑战：不论后续校验是否通过，挑战只有这一次机会。过期的返回 false。
func (p *Passkeys) consume(key challengeKey) (pendingChallenge, bool) {
	now := p.clock.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.pending[key]
	if !ok {
		return pendingChallenge{}, false
	}
	delete(p.pending, key)
	if !now.Before(c.expires) {
		return pendingChallenge{}, false
	}
	return c, true
}

// ---- 设备 ----

// device 重新读出设备并要求它存在、未吊销。需要 admin 时（注册）role 不符返回 [ErrRoleNotAllowed]。
func (p *Passkeys) device(ctx context.Context, deviceID string, action string) (Device, error) {
	d, err := p.store.GetDevice(ctx, deviceID)
	if err != nil {
		return Device{}, err
	}
	if d.Revoked() {
		return Device{}, ErrDeviceRevoked
	}
	if action == "" {
		if d.Role != RoleAdmin {
			return Device{}, ErrRoleNotAllowed
		}
		return d, nil
	}
	if allowed, reauth := Authorize(d.Role, action); !allowed || !reauth {
		return Device{}, ErrRoleNotAllowed
	}
	return d, nil
}

func (p *Passkeys) auditOrigin(req PasskeyRequest) Origin {
	return Origin{Actor: "user", Client: ClientWeb, RemoteAddr: remoteAddrForAudit(req.RemoteAddr)}
}

// fail 计一次失败（来源限速）并写 remote.security 审计；审计写入失败只记日志，不改变拒绝的结论。
func (p *Passkeys) fail(ctx context.Context, req PasskeyRequest, reason string, fields map[string]any) {
	p.limiter.Fail(SourceKey(req.RemoteAddr))
	if fields == nil {
		fields = map[string]any{}
	}
	fields["device_id"] = req.DeviceID
	if err := p.store.RecordSecurity(ctx, p.auditOrigin(req), reason, fields); err != nil {
		p.log.Error("写 remote.security 审计失败", "reason", reason, "error", err)
	}
}

func (p *Passkeys) locked(req PasskeyRequest) error {
	if wait, locked := p.limiter.Check(SourceKey(req.RemoteAddr)); locked {
		return &LockedError{RetryAfter: wait}
	}
	return nil
}

// ---- 注册 ----

// BeginRegistration 为已认证的 admin 设备签发注册挑战。来源不是 HTTPS + 域名返回 [*PasskeyUnavailableError]；
// 设备不存在 / 已吊销 / 不是 admin 分别返回 [ErrDeviceNotFound] / [ErrDeviceRevoked] / [ErrRoleNotAllowed]。
func (p *Passkeys) BeginRegistration(ctx context.Context, req PasskeyRequest) (RegistrationOptions, error) {
	po, err := CheckPasskeyOrigin(req.Secure, req.Host)
	if err != nil {
		return RegistrationOptions{}, err
	}
	dev, err := p.device(ctx, req.DeviceID, "")
	if err != nil {
		return RegistrationOptions{}, err
	}
	existing, err := p.store.ListPasskeys(ctx, dev.DeviceID, false)
	if err != nil {
		return RegistrationOptions{}, err
	}
	exclude := []string{}
	for _, pk := range existing {
		if pk.RPID == po.RPID {
			exclude = append(exclude, pk.CredID)
		}
	}
	ch, exp, err := p.issue(challengeKey{deviceID: dev.DeviceID, kind: kindRegister}, po)
	if err != nil {
		return RegistrationOptions{}, err
	}
	return RegistrationOptions{
		Challenge: base64.RawURLEncoding.EncodeToString(ch), RPID: po.RPID, Origin: po.Origin,
		UserID: dev.DeviceID, UserName: dev.Name, ExcludeCredIDs: exclude, ExpiresAt: exp,
	}, nil
}

// FinishRegistration 校验注册响应并把 Passkey（只含公钥与凭据 ID）写入 remote_passkeys。
// device_id 格式不合法返回 [ErrInvalid]（先于限速与挑战，不写审计）；来源被锁定返回 [ErrLocked]（挑战不被消耗）；挑战无效返回 [ErrPasskeyChallengeInvalid]；注册数据不通过返回 [ErrPasskeyInvalid]
// （同时满足底层 WebAuthn 哨兵）；凭据已登记返回 [ErrPasskeyExists]。后两类与挑战无效都计入限速并写 remote.security 审计。
func (p *Passkeys) FinishRegistration(ctx context.Context, req PasskeyRequest, attestationObject, clientDataJSON []byte) (Passkey, error) {
	if !validHex(req.DeviceID, DeviceIDLen) {
		return Passkey{}, fmt.Errorf("%w: device_id 必须是 %d 位小写十六进制", ErrInvalid, DeviceIDLen)
	}
	if err := p.locked(req); err != nil {
		return Passkey{}, err
	}
	po, err := CheckPasskeyOrigin(req.Secure, req.Host)
	if err != nil {
		return Passkey{}, err
	}
	pc, ok := p.consume(challengeKey{deviceID: req.DeviceID, kind: kindRegister})
	if !ok || pc.po != po {
		p.fail(ctx, req, ReasonChallengeInvalid, map[string]any{"kind": string(kindRegister)})
		return Passkey{}, ErrPasskeyChallengeInvalid
	}
	dev, err := p.device(ctx, req.DeviceID, "")
	if err != nil {
		return Passkey{}, err
	}
	cred, err := VerifyRegistration(RegistrationInput{
		RPID: po.RPID, Origin: po.Origin, Challenge: pc.challenge, RequireUV: true,
		AttestationObject: attestationObject, ClientDataJSON: clientDataJSON,
	})
	if err != nil {
		p.fail(ctx, req, ReasonRegistrationFailed, nil)
		return Passkey{}, fmt.Errorf("%w: %w", ErrPasskeyInvalid, err)
	}
	pk, err := p.store.RegisterPasskey(ctx, p.auditOrigin(req), PasskeyParams{
		DeviceID: dev.DeviceID, CredID: cred.CredID, PublicKeyCOSE: cred.PublicKeyCOSE, SignCount: int64(cred.SignCount), RPID: po.RPID,
	})
	if err != nil {
		if errors.Is(err, ErrPasskeyExists) {
			// 当前只支持 none attestation，调用方可构造任意 cred_id；重复登记与其他注册失败同样计入限速并审计，不能不受限地探测已登记的凭据。
			p.fail(ctx, req, ReasonRegistrationFailed, map[string]any{"cred_id": cred.CredID})
		}
		return Passkey{}, err
	}
	p.limiter.Succeed(SourceKey(req.RemoteAddr))
	return pk, nil
}

// ---- 断言 ----

// BeginAssertion 为已认证设备签发针对高危动作 action（[Authorize] 登记为 requireReauth 的完整方法名）的断言挑战。
// 来源不是 HTTPS + 域名返回 [*PasskeyUnavailableError]；设备在当前域名下没有有效 Passkey 返回 [ErrNoPasskey]（应改用本机确认码）；
// 设备角色不允许该动作返回 [ErrRoleNotAllowed]；action 不是高危动作返回 [ErrInvalid]。
func (p *Passkeys) BeginAssertion(ctx context.Context, req PasskeyRequest, action string) (AssertionOptions, error) {
	if err := validateBinding(req.DeviceID, action); err != nil {
		return AssertionOptions{}, err
	}
	po, err := CheckPasskeyOrigin(req.Secure, req.Host)
	if err != nil {
		return AssertionOptions{}, err
	}
	dev, err := p.device(ctx, req.DeviceID, action)
	if err != nil {
		return AssertionOptions{}, err
	}
	pks, err := p.store.ListPasskeys(ctx, dev.DeviceID, false)
	if err != nil {
		return AssertionOptions{}, err
	}
	allow := []string{}
	for _, pk := range pks {
		if pk.RPID == po.RPID {
			allow = append(allow, pk.CredID)
		}
	}
	if len(allow) == 0 {
		return AssertionOptions{}, ErrNoPasskey
	}
	ch, exp, err := p.issue(challengeKey{deviceID: dev.DeviceID, kind: kindAssert, action: action}, po)
	if err != nil {
		return AssertionOptions{}, err
	}
	return AssertionOptions{
		Challenge: base64.RawURLEncoding.EncodeToString(ch), RPID: po.RPID, Action: action, AllowCredIDs: allow, ExpiresAt: exp,
	}, nil
}

// FinishAssertion 校验断言响应，通过后签发绑定 (设备, action) 的授权令牌（[ReauthMethodPasskey]，带 cred_id）。
// credID 是认证器返回的凭据 ID（base64url）。校验顺序：来源锁定 → 来源 → 挑战（单次，过期 / 重放被拒）→ 设备 → 凭据归属与 RP ID
// → [VerifyAssertion]（clientData / rpIdHash / UP+UV / 签名）→ sign_count 规则。
// 来源被锁定返回 [ErrLocked]（挑战不被消耗）；挑战无效 [ErrPasskeyChallengeInvalid]；凭据或签名不通过 [ErrPasskeyInvalid]；
// sign_count 回退 [ErrSignCountRegression]（回退由 [Store.AdvancePasskeySignCount] 同事务写 remote.security 审计）。
// 除来源锁定与设备状态错误外，失败都计入限速。
func (p *Passkeys) FinishAssertion(ctx context.Context, req PasskeyRequest, action, credID string, authData, clientDataJSON, signature []byte) (ReauthToken, error) {
	if err := validateBinding(req.DeviceID, action); err != nil {
		return ReauthToken{}, err
	}
	if err := p.locked(req); err != nil {
		return ReauthToken{}, err
	}
	po, err := CheckPasskeyOrigin(req.Secure, req.Host)
	if err != nil {
		return ReauthToken{}, err
	}
	pc, ok := p.consume(challengeKey{deviceID: req.DeviceID, kind: kindAssert, action: action})
	if !ok || pc.po != po {
		p.fail(ctx, req, ReasonChallengeInvalid, map[string]any{"kind": string(kindAssert), "action": action})
		return ReauthToken{}, ErrPasskeyChallengeInvalid
	}
	dev, err := p.device(ctx, req.DeviceID, action)
	if err != nil {
		return ReauthToken{}, err
	}
	reject := func(cause error) (ReauthToken, error) {
		fields := map[string]any{"action": action}
		if validateCredID(credID) == nil {
			fields["cred_id"] = credID
		}
		p.fail(ctx, req, ReasonAssertionRejected, fields)
		if cause == nil {
			return ReauthToken{}, ErrPasskeyInvalid
		}
		return ReauthToken{}, fmt.Errorf("%w: %w", ErrPasskeyInvalid, cause)
	}
	if validateCredID(credID) != nil {
		return reject(nil)
	}
	pk, err := p.store.GetPasskey(ctx, credID)
	switch {
	case errors.Is(err, ErrPasskeyNotFound):
		return reject(nil)
	case err != nil:
		return ReauthToken{}, err
	case pk.Revoked() || pk.DeviceID != dev.DeviceID || pk.RPID != po.RPID:
		return reject(nil)
	}
	ad, err := VerifyAssertion(AssertionInput{
		PublicKeyCOSE: pk.PublicKeyCOSE, RPID: po.RPID, Origin: po.Origin, Challenge: pc.challenge, RequireUV: true,
		AuthData: authData, ClientDataJSON: clientDataJSON, Signature: signature,
	})
	if err != nil {
		return reject(err)
	}
	switch err := p.store.AdvancePasskeySignCount(ctx, p.auditOrigin(req), pk.CredID, ad.SignCount); {
	case errors.Is(err, ErrSignCountRegression):
		p.limiter.Fail(SourceKey(req.RemoteAddr)) // 审计已由 AdvancePasskeySignCount 同事务写入
		return ReauthToken{}, err
	case errors.Is(err, ErrPasskeyRevoked), errors.Is(err, ErrPasskeyNotFound), errors.Is(err, ErrDeviceRevoked):
		return reject(err)
	case err != nil:
		return ReauthToken{}, err
	}
	tok, err := p.reauth.IssueToken(dev.DeviceID, action, ReauthMethodPasskey, pk.CredID, p.tokTTL)
	if err != nil {
		return ReauthToken{}, err
	}
	p.limiter.Succeed(SourceKey(req.RemoteAddr))
	return tok, nil
}

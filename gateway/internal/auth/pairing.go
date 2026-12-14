package auth

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

const (
	// DefaultPairingTTL 是配对码的默认有效期。
	DefaultPairingTTL = 5 * time.Minute
	// MaxPairingTTL 是配对码有效期的上限。
	MaxPairingTTL = time.Hour
	// DefaultMaxFailures 是同一个配对码允许的错误尝试次数：第 N 次错误即把它作废。
	DefaultMaxFailures = 5
)

// 配对流程的错误，用 errors.Is 判断；[StatusError] 把它们映射成 gRPC 状态码。
var (
	// ErrAlreadyPaired 表示网关已经配对了一个内核（平台阶段一个网关同时只配对一个内核），须先在网关本机 unpair。
	ErrAlreadyPaired = errors.New("auth: 网关已配对一个内核，请先在网关本机执行 unpair")
	// ErrNoClientCert 表示握手中没有出示客户端证书。
	ErrNoClientCert = errors.New("auth: 握手中未出示客户端证书")
	// ErrInvalidArgument 表示配对码或 kernel_id 为空或格式不合法。
	ErrInvalidArgument = errors.New("auth: 配对码或 kernel_id 无效")
	// ErrPairingDenied 表示配对码无效、已过期、已被使用或已因连续失败而锁定（对客户端不区分）。
	ErrPairingDenied = errors.New("auth: 配对码无效、已过期、已被使用或已锁定")
	// ErrPersist 表示白名单持久化失败：配对没有成功，配对码没有被消耗。
	ErrPersist = errors.New("auth: 持久化配对结果失败")
)

// DenyReason 是配对码被拒绝的真实原因，只供本机日志与测试，绝不返回给客户端。
type DenyReason string

// 配对码被拒绝的原因。
const (
	// ReasonNoSession 表示当前没有有效的配对会话（从未创建、已被使用、已被新码取代或已因连续失败作废）。
	ReasonNoSession DenyReason = "no_session"
	// ReasonExpired 表示配对码已过期。
	ReasonExpired DenyReason = "expired"
	// ReasonMismatch 表示配对码与当前会话的不符（含重用旧码），已计入失败次数。
	ReasonMismatch DenyReason = "mismatch"
	// ReasonLocked 表示这次错误尝试使失败次数达到上限，会话已作废。
	ReasonLocked DenyReason = "locked"
)

// DeniedError 满足 errors.Is(err, ErrPairingDenied)，错误文本对所有原因都相同。
type DeniedError struct{ Reason DenyReason }

func (*DeniedError) Error() string { return ErrPairingDenied.Error() }

// Is 让 errors.Is(err, ErrPairingDenied) 成立。
func (*DeniedError) Is(target error) bool { return target == ErrPairingDenied }

// PeerStore 是配对会话依赖的白名单存储，由 *state.Store 满足；测试用它注入落盘失败。
type PeerStore interface {
	// Peers 返回已配对内核列表。
	Peers() []state.PairedKernel
	// Fingerprints 返回已配对内核的指纹列表，供 mTLS 白名单每次握手实时取用。
	Fingerprints() []string
	// AddPeer 原子持久化一个已配对内核；成功返回后它立即出现在 Fingerprints 里，失败则白名单不变。
	AddPeer(state.PairedKernel) error
}

// PairingConfig 是 [NewPairing] 的参数。
type PairingConfig struct {
	// ServerFingerprint 是网关叶证书的完整 SHA-256 指纹，内嵌进配对码，也是 Pair 响应与 gateway_id 的来源。必填。
	ServerFingerprint string
	// CACertPEM 是 Pair 响应里返回的网关 CA 证书（仅作信息保留）。
	CACertPEM []byte
	// Peers 是已配对内核白名单。必填。
	Peers PeerStore
	// Clock 是配对码过期判断用的时钟，nil 为系统时间。
	Clock gwcrypto.Clock
	// DefaultTTL 是 CreatePairingCode 未指定有效期时的取值，0 为 [DefaultPairingTTL]。
	DefaultTTL time.Duration
	// MaxFailures 是错误尝试次数上限，0 为 [DefaultMaxFailures]。
	MaxFailures int
}

// Pairing 管理唯一的一次性配对会话，并发安全。
type Pairing struct {
	cfg       PairingConfig
	gatewayID string

	// pairMu 串行化 CreatePairingCode 与 Pair（含白名单落盘 I/O），保证“单次成功即销毁”不被并发打穿；
	// mu 只保护会话字段，持有期间不做 I/O，所以 TLS 握手热路径上的 [Pairing.Active] 不会被落盘阻塞。
	pairMu sync.Mutex
	mu     sync.Mutex
	sess   *session
}

type session struct {
	code      gwcrypto.PairingCode
	expiresAt time.Time
	failures  int
}

// NewPairing 校验 cfg 并创建配对会话管理器。
func NewPairing(cfg PairingConfig) (*Pairing, error) {
	if cfg.Peers == nil {
		return nil, errors.New("auth: PairingConfig.Peers 不能为 nil")
	}
	fp, err := gwcrypto.ParseFingerprint(cfg.ServerFingerprint)
	if err != nil {
		return nil, fmt.Errorf("auth: 服务端指纹无效: %w", err)
	}
	gid, err := state.GatewayID(fp)
	if err != nil {
		return nil, err
	}
	cfg.ServerFingerprint = fp
	cfg.Clock = orSystem(cfg.Clock)
	switch {
	case cfg.DefaultTTL == 0:
		cfg.DefaultTTL = DefaultPairingTTL
	case cfg.DefaultTTL < 0 || cfg.DefaultTTL > MaxPairingTTL:
		return nil, fmt.Errorf("auth: DefaultTTL 必须在 (0, %s] 内", MaxPairingTTL)
	}
	switch {
	case cfg.MaxFailures == 0:
		cfg.MaxFailures = DefaultMaxFailures
	case cfg.MaxFailures < 0:
		return nil, errors.New("auth: MaxFailures 不能为负数")
	}
	return &Pairing{cfg: cfg, gatewayID: gid}, nil
}

func orSystem(c gwcrypto.Clock) gwcrypto.Clock {
	if c == nil {
		return gwcrypto.SystemClock
	}
	return c
}

// Issued 是 [Pairing.CreatePairingCode] 的结果。Code 是敏感值，用 Code.Reveal() 取明文展示给管理员，不得写入日志。
type Issued struct {
	Code      gwcrypto.PairingCode
	ExpiresAt time.Time
}

// CreatePairingCode 生成新的一次性配对码（内嵌服务端指纹）并开启配对会话，同时作废任何尚未用完的旧码。
// ttl 为 0 取默认有效期，负数或超过 [MaxPairingTTL] 返回错误。
// 网关已配对内核时返回 [ErrAlreadyPaired]，不创建会话。
func (p *Pairing) CreatePairingCode(ttl time.Duration) (Issued, error) {
	switch {
	case ttl == 0:
		ttl = p.cfg.DefaultTTL
	case ttl < 0 || ttl > MaxPairingTTL:
		return Issued{}, fmt.Errorf("auth: 配对码有效期必须在 (0, %s] 内", MaxPairingTTL)
	}
	p.pairMu.Lock()
	defer p.pairMu.Unlock()
	if len(p.cfg.Peers.Peers()) > 0 {
		p.cancelLocked()
		return Issued{}, ErrAlreadyPaired
	}
	code, err := gwcrypto.GeneratePairingCode(p.cfg.ServerFingerprint)
	if err != nil {
		return Issued{}, err
	}
	exp := p.cfg.Clock.Now().Add(ttl)
	p.mu.Lock()
	p.sess = &session{code: code, expiresAt: exp}
	p.mu.Unlock()
	return Issued{Code: code, ExpiresAt: exp}, nil
}

// Cancel 作废当前配对会话（若有）。它会等待在途的 [Pairing.Pair]（含其白名单落盘）结束再返回，
// 因此 Unpair 里 Cancel 之后的 ClearPeers 一定能看到并清掉在途配对写入的内核。锁序固定为 pairMu → mu。
func (p *Pairing) Cancel() {
	p.pairMu.Lock()
	defer p.pairMu.Unlock()
	p.cancelLocked()
}

// cancelLocked 作废会话；调用方必须已持有 pairMu。
func (p *Pairing) cancelLocked() {
	p.mu.Lock()
	p.sess = nil
	p.mu.Unlock()
}

// Active 报告当前是否有未过期、未使用、未锁定的配对会话；它就是 gwcrypto.WithPairingSession 要的回调。
// 过期的会话在这里被顺手清掉。
func (p *Pairing) Active() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sess == nil {
		return false
	}
	if !p.cfg.Clock.Now().Before(p.sess.expiresAt) {
		p.sess = nil
		return false
	}
	return true
}

// Result 是配对成功时返回给客户端的内容（对应 PairResponse）。
type Result struct {
	GatewayID         string
	ServerFingerprint string
	CACertPEM         string
}

// Pair 校验配对码并完成配对：peer 必须是握手中出示的客户端证书（以它为准，不接受请求体另给的证书）。
//
// 检查顺序固定，且除第 1、2 步外所有失败对客户端不可区分：
//  1. 握手中没有出示证书 → [ErrNoClientCert]；
//  2. 配对码或 kernelID 为空、格式不合法 → [ErrInvalidArgument]（与会话状态无关，不泄露是否有会话）；
//  3. 没有有效会话、已过期、码不符 → [*DeniedError]（码不符计入失败，达上限则整体作废）；
//  4. 已配对了内核 → [ErrAlreadyPaired] 并作废会话；
//  5. 把 peer 指纹写入白名单，失败返回 [ErrPersist]，会话与配对码保持不变；成功才销毁会话。
//
// 并发调用被串行化，同一个配对码最多成功一次。
func (p *Pairing) Pair(presentedCode, kernelID string, peer gwcrypto.PeerAuth) (Result, error) {
	if !peer.Presented || peer.Certificate == nil || peer.Fingerprint == "" {
		return Result{}, ErrNoClientCert
	}
	// 白名单指纹由握手证书本身算出，不信任 PeerAuth.Fingerprint 字段（直接调用 Pair 时它可能与证书不一致）。
	fingerprint := gwcrypto.CertFingerprintSHA256(peer.Certificate)
	if fingerprint == "" {
		return Result{}, ErrNoClientCert
	}
	if _, err := gwcrypto.ParsePairingCode(presentedCode); err != nil {
		return Result{}, fmt.Errorf("%w: 配对码格式不合法", ErrInvalidArgument)
	}
	if err := state.ValidateKernelID(kernelID); err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}

	p.pairMu.Lock()
	defer p.pairMu.Unlock()
	if err := p.checkCode(presentedCode); err != nil {
		return Result{}, err
	}
	if len(p.cfg.Peers.Peers()) > 0 {
		p.cancelLocked()
		return Result{}, ErrAlreadyPaired
	}
	now := p.cfg.Clock.Now()
	if err := p.cfg.Peers.AddPeer(state.PairedKernel{Fingerprint: fingerprint, KernelID: kernelID, PairedAtNs: now.UnixNano()}); err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrPersist, err)
	}
	p.cancelLocked() // 单次成功即销毁
	return Result{GatewayID: p.gatewayID, ServerFingerprint: p.cfg.ServerFingerprint, CACertPEM: string(p.cfg.CACertPEM)}, nil
}

// checkCode 在 mu 保护下判定配对码，并按结果推进会话（过期清除、失败计数与锁定）。
func (p *Pairing) checkCode(presented string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sess
	if s == nil {
		return &DeniedError{Reason: ReasonNoSession}
	}
	if !p.cfg.Clock.Now().Before(s.expiresAt) {
		p.sess = nil
		return &DeniedError{Reason: ReasonExpired}
	}
	if gwcrypto.VerifyPairingCode(s.code, presented) {
		return nil
	}
	s.failures++
	if s.failures >= p.cfg.MaxFailures {
		p.sess = nil
		return &DeniedError{Reason: ReasonLocked}
	}
	return &DeniedError{Reason: ReasonMismatch}
}

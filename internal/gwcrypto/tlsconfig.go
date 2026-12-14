package gwcrypto

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"time"
)

// 证书校验失败的原因，用 errors.Is 判断。握手时它们可能被 crypto/tls 再包一层。
var (
	// ErrFingerprintMismatch 表示对端叶证书的 SHA-256 指纹没有命中固定的指纹。
	ErrFingerprintMismatch = errors.New("gwcrypto: 对端证书指纹未被固定")
	// ErrCertExpired 表示证书已过期。
	ErrCertExpired = errors.New("gwcrypto: 证书已过期")
	// ErrCertNotYetValid 表示证书尚未生效。
	ErrCertNotYetValid = errors.New("gwcrypto: 证书尚未生效")
	// ErrCertUnsuitable 表示证书不满足本包的要求（缺失、密钥类型不是 ECDSA P-256、用途不含所需的 ExtKeyUsage）。
	ErrCertUnsuitable = errors.New("gwcrypto: 证书不符合要求")
	// ErrClientCertRequired 表示服务端要求客户端出示证书，但对端没有出示。
	ErrClientCertRequired = errors.New("gwcrypto: 服务端要求客户端证书")
)

// Option 调整 [NewPinnedClientTLSConfig] 与 [NewPinnedServerTLSConfig] 的行为。
type Option func(*options)

type options struct {
	clock             Clock
	allowNoClientCert bool
	pairingActive     func() bool
}

// WithClock 注入校验证书有效期用的时钟，nil 为 [SystemClock]。
func WithClock(c Clock) Option { return func(o *options) { o.clock = c } }

// AllowNoClientCert 只用于服务端：同一监听器上允许不出示客户端证书的连接（TLS 层用 RequestClientCert）。
// 出示了证书就仍必须通过校验：指纹命中白名单，或 [WithPairingSession] 报告当前处于有效配对会话。
// 未出示证书的连接 TLS 层放行，是否算“已配对内核”由 [ClientAuthFromState] 判定，
// gRPC 拦截器据此只放行配对方法。
func AllowNoClientCert() Option { return func(o *options) { o.allowNoClientCert = true } }

// WithPairingSession 只用于服务端且必须与 [AllowNoClientCert] 同用：active 返回 true 表示当前有有效的配对会话，
// 此时指纹不在白名单里的客户端证书（待配对的内核证书）只要通过有效期、用途与密钥类型校验也能完成握手。
// active 为 nil 或返回 false 时，不在白名单里的证书一律拒绝。
func WithPairingSession(active func() bool) Option {
	return func(o *options) { o.pairingActive = active }
}

func buildOptions(opts []Option) options {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	o.clock = orSystem(o.clock)
	return o
}

// NewPinnedClientTLSConfig 构造客户端 TLS 配置：强制 TLS 1.3，出示 clientCert，
// 绕过系统根证书池，只接受叶证书 SHA-256 指纹等于 expectedServerFingerprint 的服务端。
// 指纹比较是常量时间的；空或非法的指纹、已过期的服务端证书、用途不含 ServerAuth 或密钥不是 ECDSA P-256 的证书一律拒绝。
// 没有任何跳过校验的选项，也不校验主机名（身份由指纹固定保证）。
//
// 使用方在 gRPC 里经 credentials.NewTLS 使用返回值时，gRPC 会补上 ALPN；每次握手（含会话复用）都会重新校验。
func NewPinnedClientTLSConfig(clientCert tls.Certificate, expectedServerFingerprint string, opts ...Option) (*tls.Config, error) {
	o := buildOptions(opts)
	if o.allowNoClientCert || o.pairingActive != nil {
		return nil, errors.New("gwcrypto: AllowNoClientCert 与 WithPairingSession 只适用于服务端")
	}
	want, err := ParseFingerprint(expectedServerFingerprint)
	if err != nil {
		return nil, fmt.Errorf("gwcrypto: 期望的服务端指纹无效: %w", err)
	}
	leaf, err := leafOf(clientCert)
	if err != nil {
		return nil, err
	}
	if err := checkLeaf(leaf, o.clock.Now(), x509.ExtKeyUsageClientAuth); err != nil {
		return nil, fmt.Errorf("gwcrypto: 客户端自己的证书不可用: %w", err)
	}

	return newClientTLSConfig(clientCert, o, func(fp string) bool { return fingerprintInList(fp, []string{want}) }), nil
}

// NewPairingClientTLSConfig 构造“配对阶段”的客户端 TLS 配置：与 [NewPinnedClientTLSConfig] 相同（强制 TLS 1.3、出示 clientCert、
// 绕过系统根证书池、校验有效期 / 用途 / 密钥类型），区别只在服务端身份的固定方式——配对时客户端手里只有配对码，
// 还不知道完整指纹，所以：服务端叶证书指纹必须与 code 内嵌的前缀一致（[PairingCode.MatchesFingerprint]）；
// expectedServerFingerprint 非空时还必须与它完全一致，为空表示用户没有另给完整指纹。
// 没有任何跳过校验的选项：code 为零值（未经 [ParsePairingCode] 或 [GeneratePairingCode]）或 expectedServerFingerprint 非空却非法时返回错误。
// 握手通过后，调用方应从连接状态取出实际的完整服务端指纹，作为之后固定的依据。
func NewPairingClientTLSConfig(clientCert tls.Certificate, code PairingCode, expectedServerFingerprint string, opts ...Option) (*tls.Config, error) {
	o := buildOptions(opts)
	if o.allowNoClientCert || o.pairingActive != nil {
		return nil, errors.New("gwcrypto: AllowNoClientCert 与 WithPairingSession 只适用于服务端")
	}
	if !code.ok {
		return nil, fmt.Errorf("%w：配对码为空", ErrInvalidPairingCode)
	}
	var want string
	if expectedServerFingerprint != "" {
		var err error
		if want, err = ParseFingerprint(expectedServerFingerprint); err != nil {
			return nil, fmt.Errorf("gwcrypto: 期望的服务端指纹无效: %w", err)
		}
		if !code.MatchesFingerprint(want) {
			return nil, fmt.Errorf("%w：配对码内嵌的指纹前缀与给定的完整指纹不一致", ErrFingerprintMismatch)
		}
	}
	leaf, err := leafOf(clientCert)
	if err != nil {
		return nil, err
	}
	if err := checkLeaf(leaf, o.clock.Now(), x509.ExtKeyUsageClientAuth); err != nil {
		return nil, fmt.Errorf("gwcrypto: 客户端自己的证书不可用: %w", err)
	}
	return newClientTLSConfig(clientCert, o, func(fp string) bool {
		if !code.MatchesFingerprint(fp) {
			return false
		}
		return want == "" || fingerprintInList(fp, []string{want})
	}), nil
}

// newClientTLSConfig 是两个客户端构造函数共用的核心：accept 判定规范化后的服务端叶证书指纹是否被接受。
// 调用方负责在调用前校验 clientCert 自身。
func newClientTLSConfig(clientCert tls.Certificate, o options, accept func(fingerprint string) bool) *tls.Config {
	verify := func(certs []*x509.Certificate) error {
		if len(certs) == 0 {
			return fmt.Errorf("%w：服务端没有出示证书", ErrFingerprintMismatch)
		}
		if err := checkLeaf(certs[0], o.clock.Now(), x509.ExtKeyUsageServerAuth); err != nil {
			return err
		}
		if !accept(CertFingerprintSHA256(certs[0])) {
			return ErrFingerprintMismatch
		}
		return nil
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{clientCert},
		Time:         o.clock.Now,
		// 不使用系统根证书池：身份只由指纹固定决定，下面两个回调是同一个判定函数。
		// 标准校验被关闭后，唯一的准入条件就是 verify，所以它在 VerifyConnection 里再跑一遍以覆盖会话复用路径。
		InsecureSkipVerify:    true, //nolint:gosec // 由 VerifyPeerCertificate / VerifyConnection 做指纹固定校验
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error { return verifyRaw(raw, verify) },
		VerifyConnection:      func(cs tls.ConnectionState) error { return verify(cs.PeerCertificates) },
	}
}

// NewPinnedServerTLSConfig 构造服务端 TLS 配置：强制 TLS 1.3，出示 serverCert，禁用会话票据（每次握手都重新校验），
// 客户端叶证书必须通过有效期、用途（ClientAuth）与密钥类型校验，且 SHA-256 指纹命中 allowedClientFingerprints() 当前返回的列表
// （每次握手重新取，所以配对与解除配对即时生效；列表里的非法条目被忽略，列表为空则无人能通过）。
//
// 默认模式要求客户端必须出示证书。传入 [AllowNoClientCert] 后进入可选客户端证书模式，见该选项与 [WithPairingSession]。
func NewPinnedServerTLSConfig(serverCert tls.Certificate, allowedClientFingerprints func() []string, opts ...Option) (*tls.Config, error) {
	o := buildOptions(opts)
	if allowedClientFingerprints == nil {
		return nil, errors.New("gwcrypto: allowedClientFingerprints 不能为 nil")
	}
	if o.pairingActive != nil && !o.allowNoClientCert {
		return nil, errors.New("gwcrypto: WithPairingSession 必须与 AllowNoClientCert 同用")
	}
	leaf, err := leafOf(serverCert)
	if err != nil {
		return nil, err
	}
	if err := checkLeaf(leaf, o.clock.Now(), x509.ExtKeyUsageServerAuth); err != nil {
		return nil, fmt.Errorf("gwcrypto: 服务端自己的证书不可用: %w", err)
	}

	verify := func(certs []*x509.Certificate) error {
		if len(certs) == 0 {
			if o.allowNoClientCert {
				return nil
			}
			return ErrClientCertRequired
		}
		if err := checkLeaf(certs[0], o.clock.Now(), x509.ExtKeyUsageClientAuth); err != nil {
			return err
		}
		if fingerprintInList(CertFingerprintSHA256(certs[0]), allowedClientFingerprints()) {
			return nil
		}
		if o.allowNoClientCert && o.pairingActive != nil && o.pairingActive() {
			return nil
		}
		return ErrFingerprintMismatch
	}
	clientAuth := tls.RequireAnyClientCert
	if o.allowNoClientCert {
		clientAuth = tls.RequestClientCert
	}
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{serverCert},
		Time:                   o.clock.Now,
		ClientAuth:             clientAuth,
		SessionTicketsDisabled: true,
		VerifyPeerCertificate:  func(raw [][]byte, _ [][]*x509.Certificate) error { return verifyRaw(raw, verify) },
		VerifyConnection:       func(cs tls.ConnectionState) error { return verify(cs.PeerCertificates) },
	}, nil
}

// PeerAuth 描述一条已完成握手的服务端连接上的客户端身份。
type PeerAuth struct {
	// Presented 表示客户端在握手中出示了证书。
	Presented bool
	// Certificate 是客户端叶证书，未出示时为 nil。配对流程以它（而不是请求体）为准。
	Certificate *x509.Certificate
	// Fingerprint 是客户端叶证书的 SHA-256 指纹，未出示时为空。
	Fingerprint string
	// Paired 表示出示了证书且其指纹命中 allowed() 当前的白名单，即“已认证为已配对内核”。
	Paired bool
}

// ClientAuthFromState 由服务端连接的握手状态（gRPC 里取自 peer 的 credentials.TLSInfo.State）推导 [PeerAuth]。
//
// Go 的 tls.ConnectionState 无法携带自定义的每连接数据，所以“已认证”不在握手时写入，而是由 gRPC 拦截器在每次调用时
// 用同一份实时白名单重新推导：解除配对后，已建立的长连接也在下一次调用起失去权限。
// 握手状态没有对端证书、或 allowed 为 nil，Paired 为 false（fail closed）。
func ClientAuthFromState(cs tls.ConnectionState, allowed func() []string) PeerAuth {
	if len(cs.PeerCertificates) == 0 || cs.PeerCertificates[0] == nil {
		return PeerAuth{}
	}
	cert := cs.PeerCertificates[0]
	fp := CertFingerprintSHA256(cert)
	pa := PeerAuth{Presented: true, Certificate: cert, Fingerprint: fp}
	if allowed != nil && fp != "" {
		pa.Paired = fingerprintInList(fp, allowed())
	}
	return pa
}

// verifyRaw 解析 VerifyPeerCertificate 收到的原始证书链并交给 verify（只取叶证书，链里其余证书被忽略）。
func verifyRaw(raw [][]byte, verify func([]*x509.Certificate) error) error {
	if len(raw) == 0 {
		return verify(nil)
	}
	leaf, err := x509.ParseCertificate(raw[0])
	if err != nil {
		return fmt.Errorf("%w：无法解析对端证书", ErrCertUnsuitable)
	}
	return verify([]*x509.Certificate{leaf})
}

// leafOf 取出 tls.Certificate 的叶证书（总是从 Certificate[0] 重新解析），并核对私钥与它匹配且是 ECDSA P-256。
func leafOf(c tls.Certificate) (*x509.Certificate, error) {
	if len(c.Certificate) == 0 {
		return nil, fmt.Errorf("%w：tls.Certificate 没有证书", ErrCertUnsuitable)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("%w：无法解析叶证书", ErrCertUnsuitable)
	}
	signer, ok := c.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%w：缺少私钥", ErrCertUnsuitable)
	}
	pub, ok := signer.Public().(*ecdsa.PublicKey)
	if !ok || !pub.Equal(leaf.PublicKey) {
		return nil, fmt.Errorf("%w：私钥与证书不匹配", ErrCertUnsuitable)
	}
	return leaf, nil
}

// checkLeaf 校验叶证书：存在、ECDSA P-256 公钥、在有效期内、ExtKeyUsage 含 usage（或 Any）。
// 它是客户端、服务端与握手回调共用的唯一证书健康判定。
func checkLeaf(cert *x509.Certificate, now time.Time, usage x509.ExtKeyUsage) error {
	if cert == nil {
		return fmt.Errorf("%w：没有证书", ErrCertUnsuitable)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return fmt.Errorf("%w：公钥不是 ECDSA P-256", ErrCertUnsuitable)
	}
	if now.Before(cert.NotBefore) {
		return ErrCertNotYetValid
	}
	if now.After(cert.NotAfter) {
		return ErrCertExpired
	}
	for _, u := range cert.ExtKeyUsage {
		if u == usage || u == x509.ExtKeyUsageAny {
			return nil
		}
	}
	return fmt.Errorf("%w：ExtKeyUsage 不含所需用途", ErrCertUnsuitable)
}

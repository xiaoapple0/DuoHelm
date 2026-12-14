package gwcrypto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"time"
	"unicode"
)

const (
	// DefaultValidity 是 [GenerateIdentity] 在 validFor 为 0 时使用的有效期（10 年）。
	// 固定的是叶证书指纹，证书过期后只能重新配对，所以有效期取得很长；到期前 30 天的告警由使用方发布。
	DefaultValidity = 10 * 365 * 24 * time.Hour

	// MaxValidity 是 [GenerateIdentity] 接受的有效期上限（20 年），防止误传巨大时长。
	MaxValidity = 20 * 365 * 24 * time.Hour

	// MaxPrivateKeyPEMSize 是私钥 PEM 的字节上限，兼容 kernel 密钥库单个条目的 MaxValueSize（4 KiB）并留出余量。
	MaxPrivateKeyPEMSize = 2560

	// MaxCommonNameLen 是证书 CommonName 的最大字节数（RFC 5280 的 ub-common-name 为 64，CA 名要追加 " CA"）。
	MaxCommonNameLen = 60

	// ClockSkewAllowance 是签发时把 NotBefore 往前回拨的时间，容忍内核与网关两台机器之间的时钟偏差。
	ClockSkewAllowance = 5 * time.Minute
)

// Identity 是一次 [GenerateIdentity] 的产物：自签 CA 证书、由它签发的端实体（叶）证书与叶证书私钥。
// CA 私钥只在签发叶证书时存在于内存，不返回也不保存：本包不支持事后再签发，固定的是叶证书指纹。
type Identity struct {
	// CACertPEM 是自签 CA 证书的 PEM（公开信息）。
	CACertPEM []byte
	// CertPEM 是叶证书的 PEM（公开信息），同时含 ServerAuth 与 ClientAuth。
	CertPEM []byte
	// Key 是叶证书的 PKCS#8 PEM 私钥，格式化与序列化时被屏蔽。
	Key PrivateKeyPEM
	// Fingerprint 是叶证书的 SHA-256 指纹（64 位小写十六进制）。
	Fingerprint string
	// NotBefore 与 NotAfter 是叶证书的有效期（UTC，秒精度）。
	NotBefore, NotAfter time.Time
}

// String 只含指纹与有效期，不含私钥。
func (i Identity) String() string {
	return fmt.Sprintf("Identity{fingerprint=%s not_after=%s key=%s}", i.Fingerprint, i.NotAfter.UTC().Format(time.RFC3339), Redacted)
}

// GoString 同 [Identity.String]。
func (i Identity) GoString() string { return i.String() }

// Format 对所有动词都输出 [Identity.String]。
func (i Identity) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, i.String()) }

// LogValue 让 slog 只记录指纹与到期时间。
func (i Identity) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("fingerprint", i.Fingerprint),
		slog.Time("not_after", i.NotAfter.UTC()),
	)
}

// TLSCertificate 用叶证书与私钥构造可交给 tls.Config 的证书（见 [LoadKeyPair]）。
func (i Identity) TLSCertificate() (tls.Certificate, error) {
	return LoadKeyPair(i.CertPEM, i.Key.Bytes())
}

// GenerateIdentity 生成 ECDSA P-256 自签 CA 与它签发的端实体证书（ExtKeyUsage 同时含 ServerAuth 与 ClientAuth）。
//
// commonName 是叶证书的 CommonName（非空、不含控制字符、≤ [MaxCommonNameLen] 字节），CA 的名字是 commonName + " CA"。
// validFor 为 0 时取 [DefaultValidity]，负数或超过 [MaxValidity] 返回错误。有效期以 clock 为准（nil 为 [SystemClock]），
// NotBefore 比当前时间早 [ClockSkewAllowance]，CA 与叶证书的 NotAfter 相同。
// 产出的私钥 PEM 不超过 [MaxPrivateKeyPEMSize] 字节。
func GenerateIdentity(commonName string, validFor time.Duration, clock Clock) (Identity, error) {
	if err := validateCommonName(commonName); err != nil {
		return Identity{}, err
	}
	switch {
	case validFor == 0:
		validFor = DefaultValidity
	case validFor < 0:
		return Identity{}, errors.New("gwcrypto: 证书有效期不能为负数")
	case validFor > MaxValidity:
		return Identity{}, fmt.Errorf("gwcrypto: 证书有效期超过上限 %s", MaxValidity)
	}
	now := orSystem(clock).Now().UTC()
	notBefore := now.Add(-ClockSkewAllowance).Truncate(time.Second)
	notAfter := now.Add(validFor).Truncate(time.Second)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Identity{}, fmt.Errorf("gwcrypto: 生成 CA 密钥失败: %w", err)
	}
	caSerial, err := newSerial()
	if err != nil {
		return Identity{}, err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          caSerial,
		Subject:               pkix.Name{CommonName: commonName + " CA"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return Identity{}, fmt.Errorf("gwcrypto: 签发 CA 证书失败: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return Identity{}, fmt.Errorf("gwcrypto: 解析刚签发的 CA 证书失败: %w", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Identity{}, fmt.Errorf("gwcrypto: 生成端实体密钥失败: %w", err)
	}
	leafSerial, err := newSerial()
	if err != nil {
		return Identity{}, err
	}
	leafTemplate := &x509.Certificate{
		SerialNumber:          leafSerial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return Identity{}, fmt.Errorf("gwcrypto: 签发端实体证书失败: %w", err)
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return Identity{}, fmt.Errorf("gwcrypto: 解析刚签发的端实体证书失败: %w", err)
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		return Identity{}, fmt.Errorf("gwcrypto: 编码私钥失败: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if len(keyPEM) > MaxPrivateKeyPEMSize {
		return Identity{}, fmt.Errorf("gwcrypto: 私钥 PEM 为 %d 字节，超过上限 %d", len(keyPEM), MaxPrivateKeyPEMSize)
	}
	return Identity{
		CACertPEM:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		CertPEM:     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		Key:         PrivateKeyPEM(keyPEM),
		Fingerprint: CertFingerprintSHA256(leaf),
		NotBefore:   leaf.NotBefore.UTC(),
		NotAfter:    leaf.NotAfter.UTC(),
	}, nil
}

// LoadKeyPair 由叶证书 PEM 与 PKCS#8 PEM 私钥构造 tls.Certificate（Leaf 已填充），用于从磁盘或密钥库恢复身份。
// 证书必须恰好一个 CERTIFICATE 块，私钥必须是与证书匹配的 ECDSA P-256；错误文本不含私钥内容。
func LoadKeyPair(certPEM, keyPEM []byte) (tls.Certificate, error) {
	if _, err := ParseCertificatePEM(certPEM); err != nil {
		return tls.Certificate{}, err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("gwcrypto: 证书与私钥无法配对: %w", err)
	}
	if _, err := leafOf(cert); err != nil {
		return tls.Certificate{}, err
	}
	return cert, nil
}

func validateCommonName(cn string) error {
	if cn == "" {
		return errors.New("gwcrypto: commonName 不能为空")
	}
	if len(cn) > MaxCommonNameLen {
		return fmt.Errorf("gwcrypto: commonName 超过 %d 字节", MaxCommonNameLen)
	}
	for _, r := range cn {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return errors.New("gwcrypto: commonName 含控制字符或非法 UTF-8")
		}
	}
	return nil
}

// newSerial 返回 128 位随机的证书序列号（非负）。
func newSerial() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("gwcrypto: 生成证书序列号失败: %w", err)
	}
	return n, nil
}

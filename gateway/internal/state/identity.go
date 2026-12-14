package state

import (
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

const (
	identityVersion  = 1
	maxIdentityBytes = 32 << 10
	// DefaultCommonName 是网关自签证书的 CommonName。
	DefaultCommonName = "duohelm-gateway"
	// GatewayIDBytes 是 gateway_id 取自服务端叶证书指纹的字节数（编码成 32 个小写十六进制字符）。
	GatewayIDBytes = 16
)

// Identity 是网关的自签身份：叶证书 + 私钥（已组装成 tls.Certificate）与 CA 证书。
// 含私钥，所以所有格式化与 slog 输出都只含指纹与到期时间。
type Identity struct {
	// Certificate 供 TLS 服务端使用，含叶证书与私钥。
	Certificate tls.Certificate
	// CertPEM 与 CACertPEM 是公开的叶证书与 CA 证书 PEM。
	CertPEM, CACertPEM []byte
	// Fingerprint 是叶证书的 SHA-256 指纹（64 位小写十六进制）。
	Fingerprint string
	// GatewayID 是由 [GatewayID] 从 Fingerprint 推出的网关标识。
	GatewayID string
	// NotAfter 是叶证书到期时刻（UTC）；到期前 30 天的告警由使用方发布。
	NotAfter time.Time
}

// String 只含网关标识、指纹与到期时间，不含私钥。
func (i Identity) String() string {
	return fmt.Sprintf("Identity{gateway_id=%s fingerprint=%s not_after=%s}", i.GatewayID, i.Fingerprint, i.NotAfter.UTC().Format(time.RFC3339))
}

// GoString 同 [Identity.String]。
func (i Identity) GoString() string { return i.String() }

// Format 对所有动词都输出 [Identity.String]，避免 tls.Certificate 里的私钥被 %v / %+v 展开。
func (i Identity) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, i.String()) }

// LogValue 让 slog 只记录网关标识、指纹与到期时间。
func (i Identity) LogValue() slog.Value {
	return slog.GroupValue(slog.String("gateway_id", i.GatewayID), slog.String("fingerprint", i.Fingerprint), slog.Time("not_after", i.NotAfter.UTC()))
}

// GatewayID 返回服务端叶证书指纹（经 gwcrypto.ParseFingerprint 校验）的前 [GatewayIDBytes] 字节的小写十六进制（32 个字符），
// 满足密钥库条目 id 约束（`gw.key.<gateway_id>`）。
func GatewayID(fingerprint string) (string, error) {
	fp, err := gwcrypto.ParseFingerprint(fingerprint)
	if err != nil {
		return "", fmt.Errorf("state: 无法由指纹推出 gateway_id: %w", err)
	}
	raw, err := hex.DecodeString(fp)
	if err != nil || len(raw) < GatewayIDBytes {
		return "", errors.New("state: 无法由指纹推出 gateway_id")
	}
	return hex.EncodeToString(raw[:GatewayIDBytes]), nil
}

// identityDoc 是 identity.json 的线格式；证书、CA 与私钥在同一个文件里，所以一次原子重命名要么整体出现、要么完全不出现，
// 首次启动中途崩溃不会留下“只有私钥没有证书”的半成品。
type identityDoc struct {
	Version   int    `json:"version"`
	CACertPEM string `json:"ca_cert_pem"`
	CertPEM   string `json:"cert_pem"`
	KeyPEM    string `json:"key_pem"`
}

// LoadOrCreateIdentity 返回网关身份：identity.json 缺失（首次启动）时用 gwcrypto 生成 10 年期的自签 CA 与叶证书并原子落盘
// （POSIX 0600；Windows 受保护的私有 DACL 并按同一个句柄复核）；已存在则读取并校验。
//
// 已存在但不可信（权限过宽、格式不符、证书与私钥不匹配、叶证书不是该 CA 签发）返回 [ErrCorrupt]，绝不重新生成——
// 重新生成会静默改变服务端指纹，让所有已配对内核的指纹固定失效。过期的证书照常返回，由 TLS 配置构造时拒绝。
// clock 为 nil 用系统时间，仅用于首次生成时的有效期。
func (s *Store) LoadOrCreateIdentity(commonName string, clock gwcrypto.Clock) (Identity, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	data, err := readPrivateFile(s.dir, identityFile, maxIdentityBytes)
	if errors.Is(err, os.ErrNotExist) {
		return s.createIdentity(commonName, clock)
	}
	if err != nil {
		return Identity{}, err
	}
	var doc identityDoc
	if err := decodeStrict(identityFile, data, &doc, "version", "ca_cert_pem", "cert_pem", "key_pem"); err != nil {
		return Identity{}, err
	}
	if doc.Version != identityVersion {
		return Identity{}, fmt.Errorf("%w: %s 的 version %d 不认识（只认识 %d）", ErrCorrupt, identityFile, doc.Version, identityVersion)
	}
	id, err := buildIdentity([]byte(doc.CACertPEM), []byte(doc.CertPEM), []byte(doc.KeyPEM))
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %s: %w", ErrCorrupt, identityFile, err)
	}
	return id, nil
}

func (s *Store) createIdentity(commonName string, clock gwcrypto.Clock) (Identity, error) {
	gen, err := gwcrypto.GenerateIdentity(commonName, 0, clock)
	if err != nil {
		return Identity{}, fmt.Errorf("state: 生成网关身份: %w", err)
	}
	data, err := json.Marshal(identityDoc{Version: identityVersion, CACertPEM: string(gen.CACertPEM), CertPEM: string(gen.CertPEM), KeyPEM: string(gen.Key.Bytes())})
	if err != nil {
		return Identity{}, fmt.Errorf("state: 编码 %s: %w", identityFile, err)
	}
	if err := writeFileAtomic(s.dir, identityFile, append(data, '\n')); err != nil {
		return Identity{}, err
	}
	return buildIdentity(gen.CACertPEM, gen.CertPEM, gen.Key.Bytes())
}

// buildIdentity 校验证书、私钥与 CA 的一致性并组装 [Identity]。错误文本不含私钥。
func buildIdentity(caPEM, certPEM, keyPEM []byte) (Identity, error) {
	cert, err := gwcrypto.LoadKeyPair(certPEM, keyPEM)
	if err != nil {
		return Identity{}, err
	}
	ca, err := gwcrypto.ParseCertificatePEM(caPEM)
	if err != nil {
		return Identity{}, err
	}
	if !ca.IsCA {
		return Identity{}, errors.New("CA 证书不是 CA")
	}
	if err := cert.Leaf.CheckSignatureFrom(ca); err != nil {
		return Identity{}, errors.New("叶证书不是该 CA 签发的")
	}
	fp := gwcrypto.CertFingerprintSHA256(cert.Leaf)
	gid, err := GatewayID(fp)
	if err != nil {
		return Identity{}, err
	}
	return Identity{Certificate: cert, CertPEM: certPEM, CACertPEM: caPEM, Fingerprint: fp, GatewayID: gid, NotAfter: cert.Leaf.NotAfter.UTC()}, nil
}

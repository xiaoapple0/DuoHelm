package gwcrypto

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
)

// FingerprintHexLen 是规范指纹（SHA-256 的小写十六进制）的长度。
const FingerprintHexLen = 2 * sha256.Size

// ErrInvalidFingerprint 表示指纹字符串不是合法的 SHA-256 指纹。错误文本不回显输入。
var ErrInvalidFingerprint = errors.New("gwcrypto: 非法的证书指纹")

// CertFingerprintSHA256 返回证书 DER 的 SHA-256，规范形式为 64 位小写十六进制。
// cert 为 nil 或没有 DER 内容时返回空串；空串不是合法指纹，任何比对都不会命中它。
func CertFingerprintSHA256(cert *x509.Certificate) string {
	if cert == nil || len(cert.Raw) == 0 {
		return ""
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// ParseFingerprint 严格校验并规范化一个 SHA-256 指纹，返回 64 位小写十六进制。
// 只接受两种写法：64 位十六进制（大小写均可），或 openssl 风格的 32 组以冒号分隔的两位十六进制。
// 不裁剪空白，也不接受前缀、后缀、其他分隔符或长度不符的输入；错误文本不回显输入。
func ParseFingerprint(s string) (string, error) {
	var hexPart string
	switch len(s) {
	case FingerprintHexLen:
		hexPart = s
	case 3*sha256.Size - 1:
		b := make([]byte, 0, FingerprintHexLen)
		for i := 0; i < len(s); i++ {
			if i%3 == 2 {
				if s[i] != ':' {
					return "", fmt.Errorf("%w：冒号分隔写法的分隔符位置不对", ErrInvalidFingerprint)
				}
				continue
			}
			b = append(b, s[i])
		}
		hexPart = string(b)
	default:
		return "", fmt.Errorf("%w：长度应为 %d 位十六进制，实际 %d 字节", ErrInvalidFingerprint, FingerprintHexLen, len(s))
	}
	out := make([]byte, len(hexPart))
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
			out[i] = c
		case c >= 'A' && c <= 'F':
			out[i] = c + ('a' - 'A')
		default:
			return "", fmt.Errorf("%w：含非十六进制字符", ErrInvalidFingerprint)
		}
	}
	return string(out), nil
}

// fingerprintInList 判断规范指纹 got 是否在 allowed 中，逐项做常量时间比较且不提前返回。
// allowed 里无法通过 [ParseFingerprint] 的条目（含空串）被忽略，永远不会命中（fail closed）。
func fingerprintInList(got string, allowed []string) bool {
	if len(got) != FingerprintHexLen {
		return false
	}
	match := 0
	for _, a := range allowed {
		canon, err := ParseFingerprint(a)
		if err != nil {
			continue
		}
		match |= subtle.ConstantTimeCompare([]byte(got), []byte(canon))
	}
	return match == 1
}

// ParseCertificatePEM 解析恰好包含一个 CERTIFICATE 块的 PEM：块头、其他块类型与尾随的非空白数据都会被拒绝。
func ParseCertificatePEM(certPEM []byte) (*x509.Certificate, error) {
	// pem.Decode 会跳过块之前的任何文本，这里要求块紧跟在（可选的）空白之后开始。
	if !bytes.HasPrefix(bytes.TrimLeft(certPEM, " \t\r\n"), []byte("-----BEGIN CERTIFICATE-----")) {
		return nil, errors.New("gwcrypto: 证书 PEM 无效：需要恰好一个 CERTIFICATE 块")
	}
	block, rest := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
		return nil, errors.New("gwcrypto: 证书 PEM 无效：需要恰好一个 CERTIFICATE 块")
	}
	for _, c := range rest {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return nil, errors.New("gwcrypto: 证书 PEM 无效：CERTIFICATE 块之后还有多余内容")
		}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("gwcrypto: 解析证书失败: %w", err)
	}
	return cert, nil
}

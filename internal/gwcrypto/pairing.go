package gwcrypto

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

const (
	pairingVersion     byte = 1
	pairingSecretLen        = 16 // 128 bit 随机熵
	pairingPrefixLen        = 10 // 内嵌的服务端指纹前 10 字节
	pairingCheckLen         = 3  // 校验位（截断的 SHA-256）
	pairingRawLen           = 1 + pairingSecretLen + pairingPrefixLen + pairingCheckLen
	pairingCharLen          = pairingRawLen * 8 / 5 // 30 字节恰为 48 个 Base32 字符，无填充
	pairingGroupLen         = 4
	pairingCheckDomain      = "duohelm-gateway-pairing-code-v1"
	maxPairingInputLen      = 128 // 超过即拒绝，避免对超长输入做无意义的处理
)

// PairingCodeLen 是配对码去掉分隔符后的字符数（48 个 Base32 字符）。
const PairingCodeLen = pairingCharLen

// ErrInvalidPairingCode 表示配对码格式、版本或校验位不正确。错误文本不回显输入。
var ErrInvalidPairingCode = errors.New("gwcrypto: 配对码无效")

var pairingEnc = base32.StdEncoding.WithPadding(base32.NoPadding)

// PairingCode 是一次性配对码：128 bit 随机熵 + 服务端叶证书指纹的前 10 字节 + 校验位。
// 内核拿到配对码即可强制校验服务端身份（见 [PairingCode.MatchesFingerprint]），无需另输完整指纹。
//
// 配对码是敏感值：String / Format / GoString / slog / MarshalText（含 JSON）一律输出 [Redacted]，
// 只有显式调用 [PairingCode.Reveal] 才得到明文（例如 `duohelm-gateway pair` 向用户展示时）。零值无效。
type PairingCode struct {
	ok     bool
	secret [pairingSecretLen]byte
	prefix [pairingPrefixLen]byte
}

// GeneratePairingCode 用系统随机源生成配对码并内嵌 serverFingerprint（经 [ParseFingerprint] 校验）的前 10 字节。
func GeneratePairingCode(serverFingerprint string) (PairingCode, error) {
	return generatePairingCode(rand.Reader, serverFingerprint)
}

func generatePairingCode(r io.Reader, serverFingerprint string) (PairingCode, error) {
	fp, err := ParseFingerprint(serverFingerprint)
	if err != nil {
		return PairingCode{}, fmt.Errorf("gwcrypto: 无法内嵌服务端指纹: %w", err)
	}
	raw, err := hex.DecodeString(fp)
	if err != nil {
		return PairingCode{}, fmt.Errorf("gwcrypto: 解码服务端指纹失败: %w", err)
	}
	c := PairingCode{ok: true}
	if _, err := io.ReadFull(r, c.secret[:]); err != nil {
		return PairingCode{}, fmt.Errorf("gwcrypto: 读取随机数失败: %w", err)
	}
	copy(c.prefix[:], raw[:pairingPrefixLen])
	return c, nil
}

// Reveal 返回配对码明文：48 个大写 Base32 字符，每 4 个一组以 "-" 分隔。调用方负责不把它写进日志、审计与错误。
func (c PairingCode) Reveal() string {
	if !c.ok {
		return ""
	}
	enc := pairingEnc.EncodeToString(c.payload())
	groups := make([]string, 0, len(enc)/pairingGroupLen)
	for i := 0; i < len(enc); i += pairingGroupLen {
		groups = append(groups, enc[i:i+pairingGroupLen])
	}
	return strings.Join(groups, "-")
}

// payload 是版本、随机秘密、指纹前缀与校验位拼成的 30 字节。
func (c PairingCode) payload() []byte {
	b := make([]byte, 0, pairingRawLen)
	b = append(b, pairingVersion)
	b = append(b, c.secret[:]...)
	b = append(b, c.prefix[:]...)
	return append(b, pairingCheck(b)...)
}

func pairingCheck(body []byte) []byte {
	h := sha256.New()
	h.Write([]byte(pairingCheckDomain))
	h.Write(body)
	return h.Sum(nil)[:pairingCheckLen]
}

// ParsePairingCode 解析用户输入或网络收到的配对码。大小写不敏感，忽略 "-" 与空格分隔符；
// 其余任何字符（含换行、制表符与非 ASCII）、长度不是 48 个字符、版本不认识或校验位不符都返回 [ErrInvalidPairingCode]。
// 先自行校验字符集，不依赖 base32 解码器（它会静默跳过 \r 与 \n）。
func ParsePairingCode(s string) (PairingCode, error) {
	if len(s) > maxPairingInputLen {
		return PairingCode{}, fmt.Errorf("%w：输入过长", ErrInvalidPairingCode)
	}
	canon := make([]byte, 0, pairingCharLen)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '-' || ch == ' ':
			continue
		case ch >= 'a' && ch <= 'z':
			ch -= 'a' - 'A'
		}
		if (ch < 'A' || ch > 'Z') && (ch < '2' || ch > '7') {
			return PairingCode{}, fmt.Errorf("%w：含不允许的字符", ErrInvalidPairingCode)
		}
		canon = append(canon, ch)
	}
	if len(canon) != pairingCharLen {
		return PairingCode{}, fmt.Errorf("%w：长度应为 %d 个字符", ErrInvalidPairingCode, pairingCharLen)
	}
	raw, err := pairingEnc.DecodeString(string(canon))
	if err != nil || len(raw) != pairingRawLen {
		return PairingCode{}, fmt.Errorf("%w：无法解码", ErrInvalidPairingCode)
	}
	if raw[0] != pairingVersion {
		return PairingCode{}, fmt.Errorf("%w：版本不受支持", ErrInvalidPairingCode)
	}
	body := raw[:pairingRawLen-pairingCheckLen]
	if subtle.ConstantTimeCompare(raw[pairingRawLen-pairingCheckLen:], pairingCheck(body)) != 1 {
		return PairingCode{}, fmt.Errorf("%w：校验位不符", ErrInvalidPairingCode)
	}
	c := PairingCode{ok: true}
	copy(c.secret[:], raw[1:1+pairingSecretLen])
	copy(c.prefix[:], raw[1+pairingSecretLen:1+pairingSecretLen+pairingPrefixLen])
	return c, nil
}

// FingerprintPrefixHex 返回内嵌的服务端指纹前 10 字节（20 位小写十六进制）；零值返回空串。
func (c PairingCode) FingerprintPrefixHex() string {
	if !c.ok {
		return ""
	}
	return hex.EncodeToString(c.prefix[:])
}

// MatchesFingerprint 判断完整的服务端叶证书指纹（经 [ParseFingerprint] 校验）是否以配对码内嵌的前缀开头，常量时间比较。
// 零值与非法指纹返回 false。内核配对时必须对握手拿到的服务端证书调用它，不一致即拒绝连接。
func (c PairingCode) MatchesFingerprint(serverFingerprint string) bool {
	if !c.ok {
		return false
	}
	fp, err := ParseFingerprint(serverFingerprint)
	if err != nil {
		return false
	}
	raw, err := hex.DecodeString(fp)
	if err != nil || len(raw) < pairingPrefixLen {
		return false
	}
	return subtle.ConstantTimeCompare(raw[:pairingPrefixLen], c.prefix[:]) == 1
}

// VerifyPairingCode 判断对端提交的配对码 presented 是否等于服务端保存的 expected：
// 解析失败、expected 为零值一律返回 false，随机秘密与内嵌指纹前缀一起做常量时间比较。
func VerifyPairingCode(expected PairingCode, presented string) bool {
	if !expected.ok {
		return false
	}
	got, err := ParsePairingCode(presented)
	if err != nil {
		return false
	}
	secretEq := subtle.ConstantTimeCompare(expected.secret[:], got.secret[:])
	prefixEq := subtle.ConstantTimeCompare(expected.prefix[:], got.prefix[:])
	return secretEq&prefixEq == 1
}

// String 返回 [Redacted]。
func (PairingCode) String() string { return Redacted }

// GoString 返回 [Redacted]。
func (PairingCode) GoString() string { return Redacted }

// Format 对所有动词都只输出 [Redacted]。
func (PairingCode) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, Redacted) }

// LogValue 让 slog 记录配对码时只输出 [Redacted]。
func (PairingCode) LogValue() slog.Value { return slog.StringValue(Redacted) }

// MarshalText 只输出 [Redacted]（JSON 同样适用），避免配对码被意外序列化。
func (PairingCode) MarshalText() ([]byte, error) { return []byte(Redacted), nil }

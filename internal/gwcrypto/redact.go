package gwcrypto

import (
	"fmt"
	"io"
	"log/slog"
)

// Redacted 是私钥与配对码在任何格式化、日志与序列化输出里的占位文本。
const Redacted = "[REDACTED]"

// PrivateKeyPEM 是 PKCS#8 PEM 私钥。它的 String / Format / GoString / slog / MarshalText（含 JSON）
// 一律输出 [Redacted]；只有显式调用 [PrivateKeyPEM.Bytes] 才能取得明文，调用方负责不把它写进日志、审计与错误。
type PrivateKeyPEM []byte

// Bytes 返回私钥 PEM 明文（不复制）。
func (k PrivateKeyPEM) Bytes() []byte { return []byte(k) }

// String 返回 [Redacted]。
func (PrivateKeyPEM) String() string { return Redacted }

// GoString 返回 [Redacted]。
func (PrivateKeyPEM) GoString() string { return Redacted }

// Format 对所有动词（%v %+v %#v %s %q %x ……）都只输出 [Redacted]。
func (PrivateKeyPEM) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, Redacted) }

// LogValue 让 slog 记录私钥时只输出 [Redacted]。
func (PrivateKeyPEM) LogValue() slog.Value { return slog.StringValue(Redacted) }

// MarshalText 只输出 [Redacted]，避免 JSON 把 []byte 私钥编码成 Base64 明文。
func (PrivateKeyPEM) MarshalText() ([]byte, error) { return []byte(Redacted), nil }

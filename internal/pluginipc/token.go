package pluginipc

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
)

const (
	tokenBytes   = 32 // 256-bit
	tokenEncoded = 43 // 32 字节的 Base64URL 无填充长度
	redacted     = "[REDACTED]"
)

// Token 是一次性会话 Token。它用闭包承载秘密，并对所有 fmt 动词、slog 与文本序列化都输出 [REDACTED]：
// fmt 打印结构体的未导出字段时不会调用字段的方法，而是用反射展开——直接放 string 会被 %+v 原样打印，
// 放指向结构体的指针在 %s 等动词下同样会被展开；函数值只会被打印成地址，不会暴露闭包捕获的内容。
// 零值无效（[Token.Valid] 为 false）。取得明文必须显式调用 [Token.Reveal]，且调用方不得把它写入日志或错误信息。
type Token struct{ reveal func() string }

func wrapToken(v string) Token { return Token{func() string { return v }} }

// NewToken 用 crypto/rand 生成 32 字节随机 Token（Base64URL 无填充）。随机源失败返回错误，不会降级。
func NewToken() (Token, error) {
	b := make([]byte, tokenBytes)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return Token{}, fmt.Errorf("pluginipc: 生成会话 Token 失败: %w", err)
	}
	return wrapToken(base64.RawURLEncoding.EncodeToString(b)), nil
}

// ParseToken 校验并包装来自环境变量的 Token 文本：必须恰好是 32 字节的 Base64URL 无填充编码。
// 错误信息不含输入内容。
func ParseToken(s string) (Token, error) {
	if len(s) != tokenEncoded {
		return Token{}, ErrInvalidToken
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != tokenBytes {
		return Token{}, ErrInvalidToken
	}
	return wrapToken(s), nil
}

// Valid 报告 Token 是否可用（非零值）。
func (t Token) Valid() bool { return t.reveal != nil && t.reveal() != "" }

// Reveal 返回明文，仅用于写入子进程环境变量与鉴权头。
func (t Token) Reveal() string {
	if t.reveal == nil {
		return ""
	}
	return t.reveal()
}

// Format 让 %v %+v %#v %s %q %x 等所有动词都只输出占位符。
func (Token) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// String 返回占位符。
func (Token) String() string { return redacted }

// GoString 返回占位符。
func (Token) GoString() string { return redacted }

// LogValue 让 slog 只记录占位符。
func (Token) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText 让 encoding/json 等文本序列化只输出占位符。
func (Token) MarshalText() ([]byte, error) { return []byte(redacted), nil }

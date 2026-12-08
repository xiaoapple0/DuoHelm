package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// MaxPayloadBytes 是规范化后 payload 的字节数上限（64 KiB）。
const MaxPayloadBytes = 64 << 10

// redacted 是敏感键的值被替换成的字符串。
const redacted = "[REDACTED]"

// sensitiveKeyParts 是会触发脱敏的键名子串（小写，按不区分大小写匹配）。
var sensitiveKeyParts = []string{"secret", "token", "password", "passphrase", "credential", "private_key"}

func isSensitiveKey(key string) bool {
	k := strings.ToLower(key)
	for _, p := range sensitiveKeyParts {
		if strings.Contains(k, p) {
			return true
		}
	}
	return false
}

// canonicalPayload 按固定三步把调用方的 payload 变成写入数据库并参与哈希的字节：
//
//  1. 规范化：json.Marshal 后用开启 UseNumber 的解码器解成只含 map[string]any、[]any、string、
//     json.Number、bool、nil 的新值（默认解码会把数字变成 float64，超过 2^53 的 int64 丢精度）；
//  2. 脱敏：在这份副本上递归处理（含数组里的 map），调用方传入的 map 不会被修改；
//  3. 序列化：再次 json.Marshal（map 键排序输出，保证确定性），超过 [MaxPayloadBytes] 拒绝。
//
// nil 与空 map 都规范化为 {}。错误信息不含 payload 的任何值。
func canonicalPayload(p map[string]any) ([]byte, error) {
	if p == nil {
		p = map[string]any{}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("%w: payload 无法序列化: %s", ErrInvalidEntry, marshalErrText(err))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%w: payload 规范化失败: %w", ErrInvalidEntry, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: payload 规范化后含多余内容", ErrInvalidEntry)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: payload 必须序列化为 JSON 对象", ErrInvalidEntry)
	}
	redact(obj)
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("%w: payload 序列化失败: %w", ErrInvalidEntry, err)
	}
	if len(out) > MaxPayloadBytes {
		return nil, fmt.Errorf("%w: payload 规范化后 %d 字节，超过上限 %d", ErrPayloadTooLarge, len(out), MaxPayloadBytes)
	}
	return out, nil
}

// marshalErrText 给出不泄露值的序列化失败原因：自定义 MarshalJSON 返回的错误文本由调用方控制，
// 可能带有敏感值，所以只报告类型；其余 encoding/json 错误只含类型或位置信息。
func marshalErrText(err error) string {
	var me *json.MarshalerError
	if errors.As(err, &me) {
		return fmt.Sprintf("类型 %v 的 MarshalJSON 失败", me.Type)
	}
	return err.Error()
}

// redact 原地处理由 canonicalPayload 刚解码出的副本：敏感键的值整体替换为 [REDACTED]（不论其类型），
// 其余值递归进入 map 与数组。
func redact(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if isSensitiveKey(k) {
				x[k] = redacted
				continue
			}
			redact(val)
		}
	case []any:
		for _, e := range x {
			redact(e)
		}
	}
}

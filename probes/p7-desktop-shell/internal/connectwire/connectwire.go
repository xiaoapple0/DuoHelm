// Package connectwire 实现 Connect 协议流式调用的分帧：每帧 1 字节标志 + 4 字节大端长度 + 负载。
// 数据帧标志 0x00（未压缩），结束帧标志 0x02，负载是 {} 或 {"error":{"code":…,"message":…}}。
// 请求消息与响应消息用同一种分帧（服务端流的请求也是一个带分帧的消息，不是裸 JSON）。
package connectwire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// 帧标志。
const (
	FlagData       byte = 0x00
	FlagEndStream  byte = 0x02
	flagCompressed byte = 0x01
)

// MaxFrame 是探针接受的单帧负载上限（防止恶意长度前缀耗尽内存）。
const MaxFrame = 1 << 20

// Encode 返回一帧的完整字节。
func Encode(flag byte, payload []byte) []byte {
	out := make([]byte, 5+len(payload))
	out[0] = flag
	binary.BigEndian.PutUint32(out[1:5], uint32(len(payload)))
	copy(out[5:], payload)
	return out
}

// EndPayload 返回结束帧的负载：code 为空表示正常结束 {}，否则是带错误的结束帧。
func EndPayload(code, message string) []byte {
	if code == "" {
		return []byte("{}")
	}
	raw, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": message}})
	return raw
}

// Read 从 r 读一帧。r 在帧边界上干净结束返回 io.EOF；帧内被截断返回 io.ErrUnexpectedEOF；
// 压缩标志、未知标志与超长帧一律报错（不猜测、不跳过）。
func Read(r io.Reader) (flag byte, payload []byte, err error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err // 0 字节读到 EOF 是 io.EOF，读到一半是 io.ErrUnexpectedEOF
	}
	flag = hdr[0]
	if flag != FlagData && flag != FlagEndStream {
		return 0, nil, fmt.Errorf("不支持的帧标志 0x%02x（含压缩帧）", flag)
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > MaxFrame {
		return 0, nil, fmt.Errorf("帧长度 %d 超过上限 %d", n, MaxFrame)
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return flag, payload, nil
}

// ReadSingleMessage 读取“恰好一个数据帧且其后没有任何内容”的请求体，返回负载。
func ReadSingleMessage(r io.Reader) ([]byte, error) {
	flag, payload, err := Read(r)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("请求体为空，缺少请求消息帧")
		}
		return nil, err
	}
	if flag != FlagData {
		return nil, fmt.Errorf("请求消息必须是数据帧，收到标志 0x%02x", flag)
	}
	var one [1]byte
	if n, _ := r.Read(one[:]); n != 0 {
		return nil, errors.New("请求消息帧之后有多余内容")
	}
	return payload, nil
}

// EndError 是解析出的结束帧：Err 为 nil 表示正常结束。
type EndError struct{ Code, Message string }

func (e *EndError) Error() string { return e.Code + ": " + e.Message }

// ParseEnd 解析结束帧负载。负载必须是 JSON 对象，且只允许 error（及 metadata）字段；error.code 不得为空。
func ParseEnd(payload []byte) (*EndError, error) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	var end struct {
		Error    *struct{ Code, Message string } `json:"error"`
		Metadata json.RawMessage                 `json:"metadata"`
	}
	dec.DisallowUnknownFields()
	if err := dec.Decode(&end); err != nil {
		return nil, fmt.Errorf("结束帧不是合法 JSON 对象: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, errors.New("结束帧在 JSON 之后还有多余内容")
	}
	if end.Error == nil {
		return nil, nil
	}
	if end.Error.Code == "" {
		return nil, errors.New("结束帧的 error.code 为空")
	}
	return &EndError{Code: end.Error.Code, Message: end.Error.Message}, nil
}

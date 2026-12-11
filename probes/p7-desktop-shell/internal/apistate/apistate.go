// Package apistate 读写 --state-dir 下的 api.json：模拟内核把“怎么连我”写在这里，外壳与检查程序从这里读。
//
// 读取一律 fail closed：文件缺失、损坏、字段缺失或地址不是回环地址都返回错误，
// 调用方不得把读取失败当成“没有内核在运行”以外的任何结论（缺失用 ErrNotExist 单独区分）。
package apistate

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
)

// FileName 是状态文件名。
const FileName = "api.json"

// MaxSafeEpoch 是 JSON 数字在 JS 里能精确表示的上限（2^53-1）；epoch 取值必须不超过它，
// 否则前端读到的 epoch 会被取整，“epoch 是否变化”的比较就不可靠。
const MaxSafeEpoch = 1<<53 - 1

// State 是 api.json 的内容。
type State struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
	Epoch uint64 `json:"epoch"`
}

// Path 返回状态文件的完整路径。
func Path(dir string) string { return filepath.Join(dir, FileName) }

// Validate 检查字段是否合规：地址必须是 127.0.0.1:<端口>，Token 必须是 64 位十六进制（32 字节），
// pid 为正，epoch 在 1..MaxSafeEpoch。地址校验是为了不会把 Token 发往被篡改的非回环地址。
func (s State) Validate() error {
	host, port, err := net.SplitHostPort(s.Addr)
	if err != nil {
		return fmt.Errorf("addr %q 不是 host:port: %w", s.Addr, err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("addr %q 不是 127.0.0.1", s.Addr)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != port { // 拒绝 "+80"、"080" 等非规范写法
		return fmt.Errorf("addr %q 的端口无效", s.Addr)
	}
	if b, err := hex.DecodeString(s.Token); err != nil || len(b) != 32 {
		return errors.New("token 必须是 32 字节的十六进制串")
	}
	if s.PID <= 0 {
		return fmt.Errorf("pid %d 无效", s.PID)
	}
	if s.Epoch == 0 || s.Epoch > MaxSafeEpoch {
		return fmt.Errorf("epoch %d 超出 1..2^53-1", s.Epoch)
	}
	return nil
}

// Read 读取并校验状态文件。文件不存在时错误满足 errors.Is(err, fs.ErrNotExist)；
// 其他任何问题（未知字段、多余内容、字段不合规）都是另一类错误，不得当作“不存在”。
func Read(dir string) (State, error) {
	raw, err := os.ReadFile(Path(dir))
	if err != nil {
		return State{}, err
	}
	var s State
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return State{}, fmt.Errorf("解析 %s: %w", FileName, err)
	}
	// 不能用 dec.More()：它遇到多余的 } 或 ] 会返回 false，`{...}}` 会被放过。必须要求下一次解码恰好是 EOF。
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return State{}, fmt.Errorf("%s 在 JSON 之后还有多余内容", FileName)
	}
	if err := s.Validate(); err != nil {
		return State{}, fmt.Errorf("%s 不合规: %w", FileName, err)
	}
	return s, nil
}

// Write 原子写入状态文件：同目录临时文件写完并刷盘后再重命名覆盖，读取方不会读到半截内容。
// POSIX 上权限为 0600，目录缺失时以 0700 创建。
func Write(dir string, s State) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, FileName+".tmp-*") // CreateTemp 创建的文件权限即 0600
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, Path(dir)); err != nil {
		cleanup()
		return err
	}
	return nil
}

// RemoveIfOwned 只在状态文件仍属于 epoch 对应的实例时才删除：
// 被强杀的旧实例留下的文件可能已被新实例覆盖，旧实例（或迟到的清理）不得删掉新实例的文件。
func RemoveIfOwned(dir string, epoch uint64) error {
	s, err := Read(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if s.Epoch != epoch {
		return nil
	}
	if err := os.Remove(Path(dir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

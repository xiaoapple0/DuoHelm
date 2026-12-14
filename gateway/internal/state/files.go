package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
)

// ErrCorrupt 表示磁盘上的状态文件存在但不可信（权限过宽、不是普通文件、格式不符、字段缺失或多余、内容校验失败）。
// Fail-Closed：它不等于“空”，调用方不得当作未初始化去覆盖或重新生成。
var ErrCorrupt = errors.New("state: 状态文件无效")

// writeFileAtomic 把 data 原子地写成 <dir>/<name>：先在同目录创建临时文件并在写入内容前收紧权限、写入、fsync，
// 再重命名覆盖目标；任一步失败都删除临时文件，原有文件保持不变。
func writeFileAtomic(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, name+".tmp-*") // CreateTemp 以 0600 创建
	if err != nil {
		return fmt.Errorf("state: 创建 %s 的临时文件: %w", name, err)
	}
	tmpName := tmp.Name()
	fail := func(step string, err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("state: %s %s: %w", step, name, err)
	}
	if err := restrictFile(tmp); err != nil {
		return fail("设置或确认临时文件权限", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fail("写临时文件", err)
	}
	if err := tmp.Sync(); err != nil {
		return fail("fsync 临时文件", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("state: 关闭 %s 的临时文件: %w", name, err)
	}
	if err := os.Rename(tmpName, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("state: 重命名为 %s: %w", name, err)
	}
	syncDir(dir) // 尽力而为：让重命名本身也落盘
	return nil
}

// readPrivateFile 读取 <dir>/<name>。文件不存在返回满足 errors.Is(err, os.ErrNotExist) 的错误（唯一表示“尚未初始化”的结果）；
// 不是普通文件（含符号链接）、权限过宽、超过 maxSize 都返回满足 errors.Is(err, ErrCorrupt) 的错误。
// 权限在读取内容之前对已打开的同一个句柄校验。
func readPrivateFile(dir, name string, maxSize int64) ([]byte, error) {
	p := filepath.Join(dir, name)
	lfi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("state: 检查 %s: %w", name, err)
	}
	if !lfi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s 不是普通文件（模式 %s），不跟随符号链接", ErrCorrupt, name, lfi.Mode().Type())
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("state: 打开 %s: %w", name, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("state: 检查 %s: %w", name, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s 不是普通文件（模式 %s）", ErrCorrupt, name, fi.Mode().Type())
	}
	if err := checkFilePerm(f, fi); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrCorrupt, name, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, fmt.Errorf("state: 读取 %s: %w", name, err)
	}
	if int64(len(data)) > maxSize {
		return nil, fmt.Errorf("%w: %s 超过 %d 字节", ErrCorrupt, name, maxSize)
	}
	return data, nil
}

// decodeStrict 把 data 严格解码到 v：顶层键必须恰好等于 keys（大小写敏感、不重复、不多不少，encoding/json 默认的
// 大小写不敏感匹配、重复键取末值、缺字段与 null 取零值都不接受），嵌套对象不允许未知字段，且 JSON 之后不得有多余内容。
// 所有失败都满足 errors.Is(err, ErrCorrupt)，错误文本不回显文件内容。
func decodeStrict(name string, data []byte, v any, keys ...string) error {
	top := json.NewDecoder(bytes.NewReader(data))
	if tok, err := top.Token(); err != nil || tok != json.Delim('{') {
		return fmt.Errorf("%w: %s 不是 JSON 对象", ErrCorrupt, name)
	}
	var seen []string
	for top.More() {
		tok, err := top.Token()
		key, ok := tok.(string)
		if err != nil || !ok {
			return fmt.Errorf("%w: %s 的键无法解析", ErrCorrupt, name)
		}
		if slices.Contains(seen, key) {
			return fmt.Errorf("%w: %s 的字段 %q 重复", ErrCorrupt, name, key)
		}
		if !slices.Contains(keys, key) {
			return fmt.Errorf("%w: %s 含未知字段 %q", ErrCorrupt, name, key)
		}
		seen = append(seen, key)
		var skip json.RawMessage
		if err := top.Decode(&skip); err != nil {
			return fmt.Errorf("%w: %s 的字段 %q 无法解析", ErrCorrupt, name, key)
		}
		// encoding/json 把 null 解码到 bool / 数字 / 字符串时静默保留零值：被改坏成 null 的开关会悄悄变成 false。
		// 状态文件的任何顶层字段都不允许为 null。
		if bytes.Equal(bytes.TrimSpace(skip), []byte("null")) {
			return fmt.Errorf("%w: %s 的字段 %q 为 null", ErrCorrupt, name, key)
		}
	}
	for _, k := range keys {
		if !slices.Contains(seen, k) {
			return fmt.Errorf("%w: %s 缺少字段 %q", ErrCorrupt, name, k)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %s 的字段类型不符", ErrCorrupt, name)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("%w: %s 的 JSON 之后还有多余内容", ErrCorrupt, name)
	}
	return nil
}

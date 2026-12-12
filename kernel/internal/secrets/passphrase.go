package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
)

// maxPassphraseFileSize 是口令文件的大小上限：口令不会长到几 KiB 以上，限制它避免被指到超大或无限的文件。
const maxPassphraseFileSize = 8192

// zero 尽力清零缓冲区。Go 的垃圾回收可能已复制过它，所以只是尽力而为。
func zero(b []byte) { clear(b) }

// trimOneNewline 只去掉末尾的一个 "\r\n" 或 "\n"（方便用 echo / 编辑器写口令文件），
// 其余字节（含其他空白、多余的换行、孤立的 "\r"）原样保留。返回值与入参共享底层数组。
func trimOneNewline(b []byte) []byte {
	if rest, ok := bytes.CutSuffix(b, []byte("\r\n")); ok {
		return rest
	}
	if rest, ok := bytes.CutSuffix(b, []byte("\n")); ok {
		return rest
	}
	return b
}

// readPassphraseFile 读取口令文件。返回的切片归调用方所有，用完必须 zero。
//
// 先打开再对同一个句柄做 Stat 与权限校验：检查针对真正被读取的那个对象（符号链接会被跟随，检查的是目标），
// 不存在“检查一个文件、读取另一个文件”的间隙。POSIX 上权限不得宽于 0600，Windows 上 DACL 必须仅本人可访问
// （见 checkPrivateFile）；去掉末尾换行后为空则报错。
func readPassphraseFile(path string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: 文件后端必须提供 PassphraseFile", ErrInvalidArgument)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("secrets: 打开口令文件: %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("secrets: 检查口令文件: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: 口令文件 %s 不是普通文件", ErrInvalidArgument, path)
	}
	if err := checkPrivateFile(path, f); err != nil {
		return nil, err
	}

	// 一次分配固定大小的缓冲区，避免 io.ReadAll 增长时在堆上留下口令的多份拷贝。
	buf := make([]byte, maxPassphraseFileSize+1)
	n, err := io.ReadFull(f, buf)
	switch {
	case err == nil: // 读满：文件超过上限
		zero(buf)
		return nil, fmt.Errorf("%w: 口令文件超过 %d 字节", ErrInvalidArgument, maxPassphraseFileSize)
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
	default:
		zero(buf[:n])
		return nil, fmt.Errorf("secrets: 读取口令文件: %w", err)
	}
	pass := trimOneNewline(buf[:n])
	if len(pass) == 0 {
		zero(buf[:n])
		return nil, fmt.Errorf("%w: 口令为空（去掉末尾一个换行后没有内容）", ErrInvalidArgument)
	}
	return pass, nil
}

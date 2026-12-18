package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
)

// MaxPassphraseSize 是口令的字节数上限（口令文件、[ReadPassphrase] 与 [LockedStore.Unlock] 共用）：
// 口令不会长到几 KiB 以上，限制它避免被指到超大或无限的文件 / 请求体。
const MaxPassphraseSize = 8192

// maxPassphraseFileSize 是口令文件的大小上限，与 [MaxPassphraseSize] 同值。
const maxPassphraseFileSize = MaxPassphraseSize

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
		zero(buf)
		return nil, fmt.Errorf("secrets: 读取口令文件: %w", err)
	}
	pass := trimOneNewline(buf[:n])
	if len(pass) == 0 {
		zero(buf[:n])
		return nil, fmt.Errorf("%w: 口令为空（去掉末尾一个换行后没有内容）", ErrInvalidArgument)
	}
	return pass, nil
}

// ReadPassphrase 从 r 流式读取口令到一块固定大小的 []byte，不经过 string（给远程解锁接口用：
// 请求体直接读进缓冲区，交给 [LockedStore.Unlock]，Unlock 返回时会清零它）。
//
// 与口令文件不同，这里不去掉末尾的换行：远程输入的每个字节都是口令的一部分。读到 r 结束为止；
// 空口令或超过 [MaxPassphraseSize] 字节返回 [ErrInvalidArgument]，读取失败返回带原因的错误，
// 这些路径都会先清零已读入的缓冲区。返回的切片归调用方所有，用完必须清零。
//
// 已知限制：调用方的 HTTP 栈（net/http 读缓冲、TLS 记录、请求体包装）可能留下无法清零的副本，
// 本函数不承诺“内存中无残留”，只保证它自己分配的缓冲区不会增长（不在堆上留下多份拷贝）并在失败时清零。
func ReadPassphrase(r io.Reader) ([]byte, error) {
	buf := make([]byte, MaxPassphraseSize+1)
	n, err := io.ReadFull(r, buf)
	switch {
	case err == nil: // 读满：超过上限
		zero(buf)
		return nil, fmt.Errorf("%w: 口令超过 %d 字节", ErrInvalidArgument, MaxPassphraseSize)
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
	default:
		zero(buf) // 整块清零：非标准 Reader 可能在返回错误前写入了超过 n 字节
		return nil, fmt.Errorf("secrets: 读取口令: %w", err)
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: 口令为空", ErrInvalidArgument)
	}
	return buf[:n:n], nil
}

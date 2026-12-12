package client

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"

	"connectrpc.com/connect"

	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// 可判别的错误类别，用 errors.Is 判断；具体错误是带说明文字的 [*Error]，错误信息不含 Token。
var (
	// ErrNotRunning 表示内核未运行：状态文件不存在，或连接被拒绝（状态文件可能残留自已退出的内核）。
	ErrNotRunning = errors.New("内核未运行")
	// ErrStateInvalid 表示状态文件存在但不可信（Fail-Closed，不尝试连接）。
	ErrStateInvalid = errors.New("状态文件无效")
	// ErrUnauthenticated 表示内核拒绝了请求里的 Token。
	ErrUnauthenticated = errors.New("鉴权失败")
	// ErrStreamIdle 表示事件流在 [StreamIdleTimeout] 内没有收到任何消息（含心跳），连接可能已断开（半开）。
	ErrStreamIdle = errors.New("事件流 90 秒内没有收到任何消息，连接可能已断开")
)

// Error 是被分类的错误：Kind 是上面三个类别之一，Msg 是给人看的说明，Err 是底层原因（可为 nil，仅供 Unwrap，不参与 Error()）。
type Error struct {
	Kind error
	Msg  string
	Err  error
}

func (e *Error) Error() string { return e.Msg }

// Unwrap 返回底层原因。
func (e *Error) Unwrap() error { return e.Err }

// Is 让 errors.Is(err, ErrNotRunning) 等按类别匹配。
func (e *Error) Is(target error) bool { return target == e.Kind }

// classifyState 把 apistate.Read 的错误分类；其他读取失败（权限、I/O）原样返回，不冒充成“未运行”。
func classifyState(path string, err error) error {
	switch {
	case errors.Is(err, apistate.ErrNotRunning):
		return &Error{Kind: ErrNotRunning, Err: err,
			Msg: fmt.Sprintf("内核未运行：找不到状态文件 %s（请先启动 duohelm daemon，或用 --data-dir 指定数据目录）", path)}
	case errors.Is(err, apistate.ErrInvalid):
		return &Error{Kind: ErrStateInvalid, Err: err, Msg: fmt.Sprintf("状态文件 %s 无效，拒绝连接: %v", path, err)}
	}
	return fmt.Errorf("读取状态文件 %s: %w", path, err)
}

// classifyCall 把一次调用返回的错误分类：已分类的、nil 与其他错误原样返回。
func classifyCall(path string, err error) error {
	var ce *Error
	switch {
	case err == nil, errors.As(err, &ce), errors.Is(err, ErrStreamIdle):
		return err
	case connect.CodeOf(err) == connect.CodeUnauthenticated:
		return &Error{Kind: ErrUnauthenticated, Err: err,
			Msg: fmt.Sprintf("内核拒绝了请求的鉴权：状态文件 %s 里的 Token 与运行中的内核不一致（可能有新的内核实例，请重试）", path)}
	case isConnRefused(err):
		return &Error{Kind: ErrNotRunning, Err: err,
			Msg: fmt.Sprintf("无法连接内核：连接被拒绝，状态文件 %s 可能残留自已退出的内核", path)}
	}
	return err
}

// wsaeconnrefused 是 Windows 的 WSAECONNREFUSED：Go 的 syscall.ECONNREFUSED 在 Windows 上是另一个常量，errors.Is 对不上。
const wsaeconnrefused = 10061

func isConnRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var errno syscall.Errno
	if runtime.GOOS == "windows" && errors.As(err, &errno) && uintptr(errno) == wsaeconnrefused {
		return true
	}
	return false
}

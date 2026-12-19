//go:build windows

package update

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// errElevationRequired 是 CreateProcess 在目标程序的清单要求管理员权限、而调用方未提权时返回的 ERROR_ELEVATION_REQUIRED（740）。
const errElevationRequired syscall.Errno = 740

const (
	seeMaskNoCloseProcess = 0x00000040
	// SEE_MASK_FLAG_NO_UI 禁止 ShellExecuteEx 在失败时弹出“找不到文件”之类的错误对话框——无人值守时对话框会让更新器永远等下去。
	// 它不影响 UAC 提权提示，那是系统另外弹出的。
	seeMaskFlagNoUI = 0x00000400
	seeMaskNoAsync  = 0x00000100
	swHide          = 0
)

// shellExecuteInfo 对应 Win32 SHELLEXECUTEINFOW，字段顺序与对齐与 C 定义一致。
type shellExecuteInfo struct {
	cbSize         uint32
	fMask          uint32
	hwnd           uintptr
	lpVerb         *uint16
	lpFile         *uint16
	lpParameters   *uint16
	lpDirectory    *uint16
	nShow          int32
	hInstApp       uintptr
	lpIDList       uintptr
	lpClass        *uint16
	hkeyClass      uintptr
	dwHotKey       uint32
	hIconOrMonitor uintptr
	hProcess       windows.Handle
}

var procShellExecuteExW = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

// elevatedFallback 在 Verbatim 命令因“需要提权”而启动失败时，改经 ShellExecuteEx 启动，由系统弹出 UAC 提示让用户确认。
// 第二个返回值为 false 表示失败原因不是提权需求，调用方应保留原错误。ShellExecuteEx 无法重定向输出，所以输出恒为空。
func elevatedFallback(ctx context.Context, c Command, cause error) ([]byte, bool, error) {
	if !errors.Is(cause, errElevationRequired) {
		return nil, false, nil
	}
	return nil, true, shellExecuteWait(ctx, c.Path, strings.Join(c.Args, " "))
}

// shellExecuteWait 以默认动词启动 path（目标清单要求管理员时系统会弹 UAC），等待它退出并检查退出码；ctx 结束时强杀。
func shellExecuteWait(ctx context.Context, path, params string) error {
	// ctx 已结束时不再启动：否则会白白弹出 UAC 并启动安装包。
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(params)
	if err != nil {
		return err
	}
	info := shellExecuteInfo{fMask: seeMaskNoCloseProcess | seeMaskFlagNoUI | seeMaskNoAsync, lpFile: file, lpParameters: p, nShow: swHide}
	info.cbSize = uint32(unsafe.Sizeof(info))
	if r, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&info))); r == 0 {
		return fmt.Errorf("ShellExecuteEx: %w", callErr)
	}
	if info.hProcess == 0 {
		return errors.New("ShellExecuteEx 没有返回进程句柄")
	}
	defer func() { _ = windows.CloseHandle(info.hProcess) }()
	for {
		ev, err := windows.WaitForSingleObject(info.hProcess, 200)
		if err != nil {
			return fmt.Errorf("等待安装进程: %w", err)
		}
		if ev == windows.WAIT_OBJECT_0 {
			break
		}
		if ctx.Err() != nil {
			_ = windows.TerminateProcess(info.hProcess, 1)
			_, _ = windows.WaitForSingleObject(info.hProcess, uint32((5 * time.Second).Milliseconds()))
			return ctx.Err()
		}
	}
	var code uint32
	if err := windows.GetExitCodeProcess(info.hProcess, &code); err != nil {
		return fmt.Errorf("读取退出码: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("安装进程以状态 %d 退出", code)
	}
	return nil
}

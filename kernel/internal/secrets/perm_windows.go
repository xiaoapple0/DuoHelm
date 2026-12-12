//go:build windows

package secrets

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/xiaoapple0/duohelm/internal/winacl"
)

// checkPrivateFile 校验已打开文件的 NTFS DACL：对调用方已经打开的这同一个句柄调用 winacl.CheckPrivateHandle
// （符号链接会被打开时跟随，检查的是目标），不再按路径重新查找，所以与 POSIX 一样没有 TOCTOU 间隙。
// 判定口径见 internal/winacl 的包注释：实际生效的 DACL 只允许当前用户、SYSTEM 与 Administrators，所有者须为当前用户或
// Administrators；os.Chmod 与 umask 在 Windows 上不设置 DACL，所以不看 POSIX 权限位。
//
// 任何校验失败（含读取不到安全描述符、遇到无法解析的 ACE 类型这类“无法确认”的情况）都按拒绝处理，
// 返回的错误都满足 errors.Is(err, ErrInsecurePermissions)，不自动修改权限。
func checkPrivateFile(name string, f *os.File) error {
	err := winacl.CheckPrivateHandle(windows.Handle(f.Fd()))
	if err == nil {
		return nil
	}
	// winacl 对句柄只能写 "<文件>" 占位符；这里换成真实路径，让错误里的 icacls 修复指引可以直接复制使用。
	return &insecureFileError{msg: "secrets: " + strings.ReplaceAll(err.Error(), "<文件>", name), cause: err}
}

// insecureFileError 同时满足 errors.Is(err, ErrInsecurePermissions) 与 errors.Is(err, winacl.ErrInsecure)。
type insecureFileError struct {
	msg   string
	cause error
}

func (e *insecureFileError) Error() string { return e.msg }

func (e *insecureFileError) Unwrap() []error { return []error{ErrInsecurePermissions, e.cause} }

// Windows 不能对目录做 fsync，重命名依赖 NTFS 自身的日志。
func syncDir(string) {}

//go:build windows

package remote

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/xiaoapple0/duohelm/internal/winacl"
)

// makePrivateDir 新建仅本人可访问的目录：一次 CreateDirectory 调用同时传入受保护且可继承的私有 DACL
// （当前用户与 SYSTEM 完全控制），目录里随后创建的文件继承同样的 DACL。path 已存在时返回满足 os.ErrExist 的错误。
func makePrivateDir(path string) error { return winacl.SetPrivateDir(path) }

// checkPrivateDir 校验 path 是未经重解析点的目录，且实际生效的 DACL 只允许当前用户、SYSTEM 与 Administrators。
func checkPrivateDir(path string) error { return winacl.CheckPrivateDir(path) }

// restrictFile 复核刚在私有目录里创建的临时文件：它继承目录的受保护 DACL，这里对同一个句柄校验，
// 复核失败（含无法读取安全描述符）就返回错误，调用方随即删除临时文件，私钥不会落盘。
func restrictFile(f *os.File) error { return checkPrivateFile(f) }

// checkKeyFile 对调用方已经打开的同一个句柄校验 DACL，不按路径重新查找，没有“先检查、再读取”之间被替换的间隙。
// fi 只在 POSIX 实现里使用（Windows 的权限位不反映 DACL）。
func checkKeyFile(f *os.File, _ os.FileInfo, _ string) error { return checkPrivateFile(f) }

func checkPrivateFile(f *os.File) error {
	err := winacl.CheckPrivateHandle(windows.Handle(f.Fd()))
	if err == nil {
		return nil
	}
	// winacl 对句柄只能写 "<文件>" 占位符；换成真实路径，让错误里的 icacls 修复指引可以直接复制使用。
	return &insecureFileError{msg: strings.ReplaceAll(err.Error(), "<文件>", f.Name()), cause: err}
}

// insecureFileError 保留原错误链：权限过宽时 errors.Is(err, winacl.ErrInsecure) 成立。
type insecureFileError struct {
	msg   string
	cause error
}

func (e *insecureFileError) Error() string { return e.msg }

func (e *insecureFileError) Unwrap() error { return e.cause }

// Windows 不能对目录做 fsync，重命名依赖 NTFS 自身的日志。
func syncDir(string) {}

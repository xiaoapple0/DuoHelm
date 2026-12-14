//go:build windows

package state

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/xiaoapple0/duohelm/internal/winacl"
)

// fileAllAccess 是 NTFS 的“完全控制”（FILE_ALL_ACCESS）；与 internal/winacl 里 SetPrivateDir 使用的掩码一致。
const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1FF

// restrictFile 在写入任何内容之前，让刚创建的临时文件只有当前用户与 SYSTEM 能访问，并按同一个句柄复核：
// 临时文件会继承数据目录的 DACL，目录被放宽时它也会继承，所以先设置受保护的 DACL（不再继承父目录），
// 再对调用方持有的句柄做 [winacl.CheckPrivateHandle] 校验，复核失败就返回错误，调用方随之删除临时文件，私钥不会落盘。
// 设权只针对本函数刚创建的临时文件，不会修改任何已存在对象的权限。
func restrictFile(f *os.File) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("读取当前用户 SID: %w", err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return fmt.Errorf("构造 SYSTEM SID: %w", err)
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{
		fullControl(user.User.Sid, windows.TRUSTEE_IS_USER),
		fullControl(system, windows.TRUSTEE_IS_WELL_KNOWN_GROUP),
	}, nil)
	// TrusteeValueFromSID 只存 SID 的地址（uintptr），不让 GC 看到引用：SetEntriesInAcl 读完之前必须保证它们存活。
	runtime.KeepAlive(user)
	runtime.KeepAlive(system)
	if err != nil {
		return fmt.Errorf("构造 DACL: %w", err)
	}
	if err := windows.SetNamedSecurityInfo(f.Name(), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		return fmt.Errorf("设置 %s 的私有 DACL: %w", f.Name(), err)
	}
	return checkHandle(f)
}

// checkFilePerm 对已打开的同一个句柄校验实际生效的 DACL（不按路径重新查找，没有先检查后读取之间被替换的间隙）。
// fi 只在 POSIX 实现里使用。
func checkFilePerm(f *os.File, _ os.FileInfo) error { return checkHandle(f) }

func checkHandle(f *os.File) error {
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

func fullControl(sid *windows.SID, typ windows.TRUSTEE_TYPE) windows.EXPLICIT_ACCESS {
	return windows.EXPLICIT_ACCESS{
		AccessPermissions: fileAllAccess,
		AccessMode:        windows.SET_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  typ,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}
}

// Windows 不能对目录做 fsync，重命名依赖 NTFS 自身的日志。
func syncDir(string) {}

//go:build windows

package apistate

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

// restrictFile 在把 Token 写进新建的临时文件之前，让它只有当前用户与 SYSTEM 能访问，并确认这一点：
//
//  1. 临时文件继承数据目录的 DACL，数据目录被放宽（例如多了 Users 的 ACE）时它也会继承；所以先对这个刚创建、
//     还没有任何内容的文件设置受保护的 DACL（SE_DACL_PROTECTED，不再继承父目录；POSIX 的 0600 在这里没有等价物，
//     os.Chmod 与 umask 不设置 DACL）；
//  2. 再对调用方持有的同一个句柄做 [winacl.CheckPrivateHandle] 校验，复核失败（含无法读取安全描述符）就返回错误，
//     Write 随之删除临时文件，Token 不会落盘。
//
// 设权针对的是本函数刚创建的临时文件，不会修改任何已存在对象的权限；按路径设权与句柄复核之间若被替换，
// 复核会拒绝（fail-closed）。重命名为 api.json 后文件保留这份 DACL。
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
	return checkPrivateFile(f)
}

// checkFilePerm 校验已打开的状态文件：对调用方已经打开的这同一个句柄调用 [winacl.CheckPrivateHandle]，
// 不按路径重新查找，所以与 POSIX 一样没有“先检查、再读取”之间被替换的 TOCTOU 间隙。
// fi 只在 POSIX 实现里使用（Windows 的权限位不反映 DACL）。
// 判定口径见 internal/winacl 的包注释：实际生效的 DACL 只允许当前用户、SYSTEM 与 Administrators，所有者须为
// 当前用户或 Administrators；读取不到安全描述符、遇到无法解析的 ACE 类型这类“无法确认”的情况同样拒绝。
// 不自动修改权限，修复由调用方按错误里的 icacls 指引手动完成。
func checkFilePerm(f *os.File, _ os.FileInfo, _ string) error { return checkPrivateFile(f) }

func checkPrivateFile(f *os.File) error {
	err := winacl.CheckPrivateHandle(windows.Handle(f.Fd()))
	if err == nil {
		return nil
	}
	// winacl 对句柄只能写 "<文件>" 占位符；换成真实路径，让错误里的 icacls 修复指引可以直接复制使用。
	return &insecureFileError{msg: strings.ReplaceAll(err.Error(), "<文件>", f.Name()), cause: err}
}

// insecureFileError 保留原错误链：权限过宽时 errors.Is(err, winacl.ErrInsecure) 成立；
// Read 再把它包进 ErrInvalid，所以调用方同时能用 errors.Is(err, ErrInvalid) 判定“不可信”。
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

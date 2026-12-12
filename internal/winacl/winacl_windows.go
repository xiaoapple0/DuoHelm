//go:build windows

package winacl

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileAllAccess 是 NTFS 的“完全控制”（FILE_ALL_ACCESS）；x/sys/windows 没有导出该常量。
// 显式写出具体权限位而不用 GENERIC_ALL，使存入 ACE 的掩码与 icacls 的 (F) 一致。
const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1FF

// SetPrivateDir 新建目录 path，并让它只有当前用户与 SYSTEM 能访问：DACL 是受保护的（不继承父目录），
// 两个主体都是完全控制并带 OBJECT_INHERIT_ACE | CONTAINER_INHERIT_ACE，所以目录里随后创建的文件与子目录继承同样的 DACL。
//
// 创建与设权由一次 CreateDirectory 调用完成（DACL 通过 SECURITY_ATTRIBUTES 传入），目录从诞生起就是私有的，
// 没有“先建后改权限”的窗口，也不会顺着任何路径上的链接改到别处的权限。path 已存在（含已存在的符号链接、
// 目录联接）时不修改它，返回满足 errors.Is(err, os.ErrExist) 的错误；上级目录必须已存在。
// 创建成功后会用 [CheckPrivateDir] 复验一次，复验不过则返回错误（目录保留，由调用方决定如何处理）。
func SetPrivateDir(path string) error {
	user, err := currentUserSID()
	if err != nil {
		return err
	}
	system := mustWellKnown(windows.WinLocalSystemSid)
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{
		fullControl(user, windows.TRUSTEE_IS_USER),
		fullControl(system, windows.TRUSTEE_IS_WELL_KNOWN_GROUP),
	}, nil)
	// TrusteeValueFromSID 只把 SID 的地址存成 uintptr，不让 GC 看到引用：SetEntriesInAcl 读完之前必须保证两个 SID 存活。
	runtime.KeepAlive(user)
	runtime.KeepAlive(system)
	if err != nil {
		return fmt.Errorf("winacl: 构造 DACL: %w", err)
	}
	sd, err := windows.NewSecurityDescriptor()
	if err != nil {
		return fmt.Errorf("winacl: 构造安全描述符: %w", err)
	}
	if err := sd.SetDACL(acl, true, false); err != nil {
		return fmt.Errorf("winacl: 设置 DACL: %w", err)
	}
	if err := sd.SetControl(windows.SE_DACL_PROTECTED, windows.SE_DACL_PROTECTED); err != nil {
		return fmt.Errorf("winacl: 设置 SE_DACL_PROTECTED: %w", err)
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	err = windows.CreateDirectory(p, sa)
	runtime.KeepAlive(acl) // sd 内部只持有 acl 的裸指针
	if err != nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	if err := CheckPrivateDir(path); err != nil {
		return fmt.Errorf("winacl: 新建的目录复验失败: %w", err)
	}
	return nil
}

// CheckPrivateDir 校验已存在的目录 path 是否“仅本人可访问”，不修改任何东西。
//
// 它以 FILE_FLAG_OPEN_REPARSE_POINT | FILE_FLAG_BACKUP_SEMANTICS 打开目录本身（不跟随重解析点），确认没有
// FILE_ATTRIBUTE_REPARSE_POINT（符号链接、目录联接等一律拒绝）且确实是目录之后，对同一个句柄读取安全描述符并判定，
// 所以不存在“先检查路径、再按路径读权限”之间被替换的窗口，也不会读到链接目标的权限。
// 过宽时返回的错误满足 errors.Is(err, ErrInsecure)，并含过宽的 SID 与修复指引。
func CheckPrivateDir(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer func() { _ = windows.CloseHandle(h) }()

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("winacl: %s 是重解析点（符号链接或目录联接），拒绝使用", path)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return fmt.Errorf("winacl: %s 不是目录", path)
	}
	return checkHandle(h, path, true)
}

// CheckPrivateHandle 校验已打开的句柄（文件或目录）是否“仅本人可访问”，句柄需要 READ_CONTROL 权限。
// 校验的是句柄指向的对象本身：调用方先打开、再校验同一个句柄，路径在其间被替换也不会影响结论。
// 错误信息里的路径是 "<文件>" / "<目录>" 占位符，调用方应自行加上真实路径。
func CheckPrivateHandle(h windows.Handle) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Errorf("winacl: 无法查询句柄属性: %w", err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return checkHandle(h, "<目录>", true)
	}
	return checkHandle(h, "<文件>", false)
}

func checkHandle(h windows.Handle, path string, isDir bool) error {
	user, err := currentUserSID()
	if err != nil {
		return err
	}
	d, err := readDescriptor(h)
	if err != nil {
		return fmt.Errorf("winacl: 读取 %s 的安全描述符: %w", path, err)
	}
	return evaluate(d, user.String(), path, isDir)
}

// readDescriptor 读取句柄的所有者与 DACL（含继承来的 ACE），转成判定函数的输入。
func readDescriptor(h windows.Handle) (descriptor, error) {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return descriptor{}, err
	}
	var d descriptor
	if owner, _, err := sd.Owner(); err != nil {
		return descriptor{}, fmt.Errorf("读取所有者: %w", err)
	} else if owner != nil {
		d.owner = owner.String()
	}
	acl, _, err := sd.DACL()
	switch {
	case errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND):
		d.state = daclMissing
		return d, nil
	case err != nil:
		return descriptor{}, fmt.Errorf("读取 DACL: %w", err)
	case acl == nil:
		d.state = daclNull
		return d, nil
	}
	for i := range uint32(acl.AceCount) {
		var a *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &a); err != nil {
			return descriptor{}, fmt.Errorf("读取第 %d 条 ACE: %w", i, err)
		}
		e := ace{typ: a.Header.AceType, flags: a.Header.AceFlags}
		// 只有允许 / 拒绝两种 ACE 的 SID 紧跟在掩码之后；其他类型（对象 ACE、回调 ACE）布局不同，不解析，交给判定函数拒绝。
		if e.typ == aceTypeAccessAllowed || e.typ == aceTypeAccessDenied {
			e.sid = (*windows.SID)(unsafe.Pointer(&a.SidStart)).String()
		}
		d.aces = append(d.aces, e)
	}
	runtime.KeepAlive(sd)
	return d, nil
}

func currentUserSID() (*windows.SID, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("winacl: 读取当前用户 SID: %w", err)
	}
	return u.User.Sid, nil
}

func mustWellKnown(t windows.WELL_KNOWN_SID_TYPE) *windows.SID {
	sid, err := windows.CreateWellKnownSid(t)
	if err != nil {
		panic(fmt.Sprintf("winacl: CreateWellKnownSid(%d): %v", t, err))
	}
	return sid
}

func fullControl(sid *windows.SID, typ windows.TRUSTEE_TYPE) windows.EXPLICIT_ACCESS {
	return windows.EXPLICIT_ACCESS{
		AccessPermissions: fileAllAccess,
		AccessMode:        windows.SET_ACCESS,
		Inheritance:       windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  typ,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}
}

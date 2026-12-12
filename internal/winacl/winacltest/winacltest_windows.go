//go:build windows

package winacltest

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// UsersSID 是 BUILTIN\Users（S-1-5-32-545）。
const UsersSID = "S-1-5-32-545"

// GrantUsers 给测试自建的目录或文件追加一条 Users 的“读取”允许 ACE（保留原有 ACE 与保护状态），
// 构造“被放宽”的场景。目录上的 ACE 带 OBJECT_INHERIT_ACE | CONTAINER_INHERIT_ACE。
func GrantUsers(t testing.TB, path string) {
	t.Helper()
	users, err := windows.StringToSid(UsersSID)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("读取 %s 的 DACL: %v", path, err)
	}
	old, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("读取 %s 的 DACL: %v", path, err)
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_READ,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(users),
		},
	}}, old)
	// TrusteeValueFromSID 只存地址（uintptr），old 指向 sd 内部：SetEntriesInAcl 读完之前必须保证 users 与 sd 存活。
	runtime.KeepAlive(users)
	runtime.KeepAlive(sd)
	if err != nil {
		t.Fatalf("构造 DACL: %v", err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatalf("追加 Users ACE 到 %s: %v", path, err)
	}
}

// MakeJunction 在 link 处建立指向 target 的目录联接（等价 mklink /J），测试结束时只摘掉联接本身、不触碰目标。
// link 必须不存在，target 必须是已存在的目录。
func MakeJunction(t testing.TB, link, target string) {
	t.Helper()
	out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J %s %s: %v\n%s", link, target, err, out)
	}
	// os.Remove 对目录联接只删除联接本身；登记在沙箱之后，先于沙箱清理执行。
	t.Cleanup(func() { _ = os.Remove(link) })
}

// DACL 是一个对象 DACL 的摘要。
type DACL struct {
	Owner     string   // 所有者 SID
	Protected bool     // 是否设置了 SE_DACL_PROTECTED（不继承父目录）
	SIDs      []string // 允许型 ACE 的主体 SID，按 ACE 顺序，不去重
	SDDL      string   // 完整的 SDDL，用于断言“DACL 未被修改”
}

// ReadDACL 读取 path 的所有者与 DACL 摘要（按路径读取，会跟随联接——测试正是用它确认联接目标没有被改动）。
func ReadDACL(t testing.TB, path string) DACL {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("读取 %s 的安全描述符: %v", path, err)
	}
	var d DACL
	d.SDDL = sd.String()
	if owner, _, err := sd.Owner(); err == nil && owner != nil {
		d.Owner = owner.String()
	}
	ctrl, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	d.Protected = ctrl&windows.SE_DACL_PROTECTED != 0
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("读取 %s 的 DACL: %v", path, err)
	}
	if acl == nil {
		return d
	}
	for i := range uint32(acl.AceCount) {
		var a *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &a); err != nil {
			t.Fatal(err)
		}
		if a.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE {
			d.SIDs = append(d.SIDs, sidOf(a))
		}
	}
	return d
}

func sidOf(a *windows.ACCESS_ALLOWED_ACE) string {
	return (*windows.SID)(unsafe.Pointer(&a.SidStart)).String()
}

// CurrentUserSID 是当前进程令牌的用户 SID 字符串。
func CurrentUserSID(t testing.TB) string {
	t.Helper()
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return u.User.Sid.String()
}

// Describe 把 DACL 摘要格式化成便于阅读的一行，用于测试失败信息。
func (d DACL) Describe() string {
	return fmt.Sprintf("owner=%s protected=%v allow=[%s]", d.Owner, d.Protected, strings.Join(d.SIDs, " "))
}

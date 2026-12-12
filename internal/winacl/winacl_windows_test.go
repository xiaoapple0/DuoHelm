//go:build windows

package winacl

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

// 允许出现在私有对象 DACL 里的主体：本人与 SYSTEM。
func privateSIDs(t *testing.T) []string {
	t.Helper()
	sys, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	s := []string{winacltest.CurrentUserSID(t), sys.String()}
	slices.Sort(s)
	return s
}

func uniqueSorted(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

func TestSetPrivateDirCreatesProtectedPrivateDACL(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "private")
	if err := SetPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	d := winacltest.ReadDACL(t, dir)
	if !d.Protected {
		t.Errorf("新建目录应设置 SE_DACL_PROTECTED: %s", d.Describe())
	}
	if got, want := uniqueSorted(d.SIDs), privateSIDs(t); !slices.Equal(got, want) {
		t.Errorf("DACL 主体 = %v，期望只有本人与 SYSTEM %v", got, want)
	}
	// 所有者取决于账户与 runner（提权管理员常为 Administrators），这里只断言不是第三方，而不是假设具体是谁。
	if d.Owner != winacltest.CurrentUserSID(t) && d.Owner != sidAdministrator {
		t.Errorf("所有者 %s 既不是当前用户也不是 Administrators", d.Owner)
	}
	if err := CheckPrivateDir(dir); err != nil {
		t.Errorf("新建目录应通过校验: %v", err)
	}

	// 子文件与子目录继承同样的 DACL，不再逐个设置。
	file := filepath.Join(dir, "duohelm.db")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, sub} {
		fd := winacltest.ReadDACL(t, p)
		if got, want := uniqueSorted(fd.SIDs), privateSIDs(t); !slices.Equal(got, want) {
			t.Errorf("%s 继承到的主体 = %v，期望 %v", p, got, want)
		}
	}
	// 同一份继承结果也通过句柄校验（文件与目录两种）。
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := CheckPrivateHandle(windows.Handle(f.Fd())); err != nil {
		t.Errorf("子文件应通过句柄校验: %v", err)
	}
}

func TestSetPrivateDirDoesNotInheritWidePermissionsFromParent(t *testing.T) {
	sb := testsandbox.New(t)
	parent := filepath.Join(sb.Root, "wideparent")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	winacltest.GrantUsers(t, parent)
	if err := CheckPrivateDir(parent); !errors.Is(err, ErrInsecure) {
		t.Fatalf("前提：被放宽的父目录应过宽: %v", err)
	}
	child := filepath.Join(parent, "child")
	if err := SetPrivateDir(child); err != nil {
		t.Fatalf("受保护 DACL 不应继承父目录的 Users ACE: %v", err)
	}
	if d := winacltest.ReadDACL(t, child); slices.Contains(d.SIDs, winacltest.UsersSID) {
		t.Errorf("子目录不应继承 Users: %s", d.Describe())
	}
}

func TestSetPrivateDirExistingIsErrExistAndUntouched(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "existing")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	before := winacltest.ReadDACL(t, dir)
	err := SetPrivateDir(dir)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("已存在的目录应返回 os.ErrExist: %v", err)
	}
	if after := winacltest.ReadDACL(t, dir); after.SDDL != before.SDDL {
		t.Errorf("已存在目录的 DACL 被修改了:\n前 %s\n后 %s", before.SDDL, after.SDDL)
	}
}

func TestSetPrivateDirRequiresExistingParent(t *testing.T) {
	sb := testsandbox.New(t)
	err := SetPrivateDir(filepath.Join(sb.Root, "missing", "child"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("上级目录不存在应返回 os.ErrNotExist: %v", err)
	}
}

func TestCheckPrivateDirRejectsWidenedDir(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "widened")
	if err := SetPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	winacltest.GrantUsers(t, dir)
	err := CheckPrivateDir(dir)
	if !errors.Is(err, ErrInsecure) {
		t.Fatalf("追加 Users ACE 后应过宽: %v", err)
	}
	for _, want := range []string{winacltest.UsersSID, "icacls", "(OI)(CI)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误信息缺少 %q: %v", want, err)
		}
	}
}

func TestCheckPrivateHandleRejectsWidenedFileWithFileHint(t *testing.T) {
	sb := testsandbox.New(t)
	file := filepath.Join(sb.Root, "secret.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	winacltest.GrantUsers(t, file)
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	err = CheckPrivateHandle(windows.Handle(f.Fd()))
	if !errors.Is(err, ErrInsecure) || !strings.Contains(err.Error(), winacltest.UsersSID) {
		t.Fatalf("被放宽的文件应过宽并含 SID: %v", err)
	}
	if strings.Contains(err.Error(), "(OI)") {
		t.Errorf("文件的修复指引不应带目录继承标志: %v", err)
	}
}

func TestCheckPrivateDirRejectsMissingAndNonDirectory(t *testing.T) {
	sb := testsandbox.New(t)
	if err := CheckPrivateDir(filepath.Join(sb.Root, "nope")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("不存在的目录应返回 os.ErrNotExist: %v", err)
	}
	file := filepath.Join(sb.Root, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckPrivateDir(file); err == nil || errors.Is(err, ErrInsecure) {
		t.Errorf("普通文件应报“不是目录”: %v", err)
	}
}

func TestJunctionIsRejectedAndTargetUntouched(t *testing.T) {
	sb := testsandbox.New(t)
	target := filepath.Join(sb.Root, "target")
	if err := SetPrivateDir(target); err != nil {
		t.Fatal(err)
	}
	// 目标本身是合法的私有目录：如果校验顺着联接读到目标，会误判为通过。
	if err := CheckPrivateDir(target); err != nil {
		t.Fatalf("前提：目标应通过: %v", err)
	}
	// 联接放在私有父目录里：它继承的 DACL 合规，只有“拒绝重解析点”能拦住它。
	parent := filepath.Join(sb.Root, "parent")
	if err := SetPrivateDir(parent); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	winacltest.MakeJunction(t, link, target)
	before := winacltest.ReadDACL(t, target)

	if err := CheckPrivateDir(link); err == nil || !strings.Contains(err.Error(), "重解析点") {
		t.Errorf("CheckPrivateDir 应拒绝 Junction: %v", err)
	}
	if err := SetPrivateDir(link); !errors.Is(err, os.ErrExist) {
		t.Errorf("SetPrivateDir 对已存在的 Junction 应返回 os.ErrExist: %v", err)
	}
	if after := winacltest.ReadDACL(t, target); after.SDDL != before.SDDL {
		t.Errorf("Junction 目标的 DACL 被修改了:\n前 %s\n后 %s", before.SDDL, after.SDDL)
	}
}

func TestCurrentUserSIDMatchesToken(t *testing.T) {
	u, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := u.String(), winacltest.CurrentUserSID(t); got != want {
		t.Errorf("currentUserSID = %s，期望 %s", got, want)
	}
}

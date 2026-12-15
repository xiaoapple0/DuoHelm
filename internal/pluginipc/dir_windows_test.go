//go:build windows

package pluginipc

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/internal/winacl"
	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

// Go 1.23+ 的 Windows 上 Lstat 对目录联接不置 ModeSymlink 而是置 ModeIrregular：
// 私有目录检查必须把它当作不安全的目录拒绝（符号链接之外的另一类重解析点）。
func TestVerifyPrivateDirRejectsJunction(t *testing.T) {
	sb := testsandbox.New(t)
	// 目标目录必须是私有的：沙箱临时目录继承自宿主 %TEMP%，可能带过宽的 ACE，会让“普通目录不受影响”的断言因无关原因失败。
	target := filepath.Join(sb.Root, "target")
	if err := winacl.SetPrivateDir(target); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(sb.Root, "link")
	winacltest.MakeJunction(t, link, target)
	if err := verifyPrivateDir(link, currentUID()); !errors.Is(err, ErrUnsafeDir) {
		t.Fatalf("目录联接应以 ErrUnsafeDir 被拒绝: %v", err)
	}
	if err := verifyPrivateDir(target, currentUID()); err != nil {
		t.Fatalf("普通目录不受影响: %v", err)
	}
}

// 新建的会话私有目录：受保护的私有 DACL（只有当前用户与 SYSTEM、不继承父目录），通过校验；
// 里面随后创建的文件（UDS 文件、就绪文件靠继承获得隔离）继承同样的 DACL，不含 Users。
func TestNewPrivateDirHasPrivateDACLOnWindows(t *testing.T) {
	sb := testsandbox.New(t)
	// 父目录故意放宽：私有目录的 DACL 必须是受保护的，不能因继承父目录而变宽。
	base := filepath.Join(sb.Root, "base")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	winacltest.GrantUsers(t, base)

	d, err := NewPrivateDir(base, TransportTCP)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if err := winacl.CheckPrivateDir(d.Path()); err != nil {
		t.Fatalf("新建的会话目录应通过校验: %v", err)
	}
	dacl := winacltest.ReadDACL(t, d.Path())
	if !dacl.Protected {
		t.Errorf("会话目录应设置 SE_DACL_PROTECTED: %s", dacl.Describe())
	}
	want := []string{winacltest.CurrentUserSID(t), "S-1-5-18"}
	if got := slices.Clone(dacl.SIDs); len(got) != 2 || !slices.Contains(got, want[0]) || !slices.Contains(got, want[1]) {
		t.Errorf("会话目录应只允许 %v: %s", want, dacl.Describe())
	}
	for _, p := range []string{d.ReadyFilePath(), d.SocketPath()} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		fd := winacltest.ReadDACL(t, p)
		if slices.Contains(fd.SIDs, winacltest.UsersSID) || len(fd.SIDs) != 2 {
			t.Errorf("%s 应继承会话目录的私有 DACL: %s", filepath.Base(p), fd.Describe())
		}
	}
	if err := verifyPrivateDir(d.Path(), currentUID()); err != nil {
		t.Errorf("verifyPrivateDir 应通过: %v", err)
	}
}

// 会话目录被放宽（追加 Users 允许 ACE）后校验失败：满足 ErrUnsafeDir，信息列出过宽的 SID 与目录的修复指引，不自动修改 DACL。
func TestVerifyPrivateDirRejectsWideDACLOnWindows(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "wide")
	if err := winacl.SetPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := verifyPrivateDir(dir, currentUID()); err != nil {
		t.Fatalf("前提：私有目录应通过: %v", err)
	}
	winacltest.GrantUsers(t, dir)
	before := winacltest.ReadDACL(t, dir)

	err := verifyPrivateDir(dir, currentUID())
	if !errors.Is(err, ErrUnsafeDir) {
		t.Fatalf("过宽的会话目录应返回 ErrUnsafeDir: %v", err)
	}
	if !errors.Is(err, winacl.ErrInsecure) {
		t.Errorf("错误链里应保留 winacl.ErrInsecure: %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, winacltest.UsersSID) || !strings.Contains(msg, "icacls") || !strings.Contains(msg, "(OI)(CI)") {
		t.Errorf("错误信息应列出过宽的 SID 与目录的 icacls 指引: %s", msg)
	}
	if after := winacltest.ReadDACL(t, dir); after.SDDL != before.SDDL {
		t.Errorf("DACL 被自动修改了:\n前 %s\n后 %s", before.SDDL, after.SDDL)
	}
}

// 创建后目录实际生效的 DACL 过宽（这里用注入的创建函数模拟：继承了过宽 ACE 的普通目录）：返回 ErrUnsafeDir，刚建的目录被摘除。
func TestNewPrivateDirWideDACLIsRemovedOnWindows(t *testing.T) {
	sb := testsandbox.New(t)
	base := filepath.Join(sb.Root, "base")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	opt := dirOptions{mkdirTemp: func(parent, pattern string) (string, error) {
		p, err := os.MkdirTemp(parent, pattern)
		if err != nil {
			return "", err
		}
		winacltest.GrantUsers(t, p)
		return p, nil
	}}
	if _, err := newPrivateDir(base, TransportTCP, opt); !errors.Is(err, ErrUnsafeDir) {
		t.Fatalf("过宽应返回 ErrUnsafeDir: %v", err)
	}
	if ents, err := os.ReadDir(base); err != nil || len(ents) != 0 {
		t.Fatalf("失败后不应留下目录: %v %v", ents, err)
	}
}

// 默认创建函数：随机名形如 pattern 里的 "*" 换成至多 10 位十进制数；父目录不存在时原样报错，不被当作“重名”重试。
func TestMkdirTempOnWindows(t *testing.T) {
	sb := testsandbox.New(t)
	re := regexp.MustCompile(`^dh-ab-\d{1,10}\.x$`)
	seen := map[string]bool{}
	for range 3 {
		p, err := mkdirTemp(sb.Root, "dh-ab-*.x")
		if err != nil {
			t.Fatal(err)
		}
		if !re.MatchString(filepath.Base(p)) || filepath.Dir(p) != sb.Root || seen[p] {
			t.Errorf("目录名不符合预期或重复: %q", p)
		}
		seen[p] = true
		if err := winacl.CheckPrivateDir(p); err != nil {
			t.Errorf("%s 应是私有目录: %v", p, err)
		}
	}
	if _, err := mkdirTemp(filepath.Join(sb.Root, "nope"), "dh-*"); err == nil || errors.Is(err, os.ErrExist) {
		t.Errorf("父目录不存在应返回非“已存在”的错误: %v", err)
	}
	if _, err := mkdirTemp(sb.Root, "a"+string(os.PathSeparator)+"b*"); err == nil {
		t.Error("含路径分隔符的 pattern 应被拒绝")
	}
}

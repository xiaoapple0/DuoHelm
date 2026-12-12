//go:build windows

package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/xiaoapple0/duohelm/internal/winacl"
	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

// requireInsecureMessage 断言错误是 ErrInsecurePermissions，信息里有过宽的 SID 与真实路径，
// 文件的 icacls 修复指引不带目录才有的 (OI)(CI) 继承标志，也不残留 winacl 的 "<文件>" 占位符。
func requireInsecureMessage(t *testing.T, err error, path string) {
	t.Helper()
	if !errors.Is(err, ErrInsecurePermissions) {
		t.Fatalf("期望 ErrInsecurePermissions，实际 %v", err)
	}
	if !errors.Is(err, winacl.ErrInsecure) {
		t.Errorf("错误链里应保留 winacl.ErrInsecure: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, winacltest.UsersSID) {
		t.Errorf("错误信息应列出过宽的 SID %s: %s", winacltest.UsersSID, msg)
	}
	if !strings.Contains(msg, path) || strings.Contains(msg, "<文件>") {
		t.Errorf("错误信息应含真实路径 %q 且不含占位符: %s", path, msg)
	}
	if !strings.Contains(msg, "icacls") || strings.Contains(msg, "(OI)") || strings.Contains(msg, "(CI)") {
		t.Errorf("文件的修复指引应含 icacls 且不带 (OI)(CI): %s", msg)
	}
}

// 口令文件被放宽（追加 Users 允许 ACE）后打开失败：不运行 Argon2、不创建 secrets.enc、不自动修改 DACL；
// 修复回只有本人的文件（新建于私有目录，继承私有 DACL）后通过。
func TestPassphraseFilePermissionsWindows(t *testing.T) {
	e := newEnv(t)
	winacltest.GrantUsers(t, e.passFile)
	before := winacltest.ReadDACL(t, e.passFile)

	_, err := e.open()
	requireInsecureMessage(t, err, e.passFile)
	if n := e.rec.calls.Load(); n != 0 {
		t.Errorf("口令文件过宽时不应运行 Argon2（%d 次）", n)
	}
	if _, err := os.Lstat(e.path()); err == nil {
		t.Error("口令文件被拒绝后不应创建 secrets.enc")
	}
	if after := winacltest.ReadDACL(t, e.passFile); after.SDDL != before.SDDL {
		t.Errorf("DACL 被自动修改了:\n前 %s\n后 %s", before.SDDL, after.SDDL)
	}

	fixed := filepath.Join(filepath.Dir(e.passFile), "fixed.txt")
	if err := os.WriteFile(fixed, []byte("correct horse battery staple\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.passFile = fixed
	e.mustOpen()
}

// secrets.enc 被放宽后打开失败，且不运行 Argon2、不改动文件。
func TestSecretsFilePermissionsWindows(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	e.mustSet(s, "k", "v")
	_ = s.Close()
	if d := winacltest.ReadDACL(t, e.path()); slices.Contains(d.SIDs, winacltest.UsersSID) {
		t.Fatalf("前提：secrets.enc 应继承数据目录的私有 DACL: %s", d.Describe())
	}
	if _, err := e.open(); err != nil {
		t.Fatalf("继承私有 DACL 的 secrets.enc 应通过校验: %v", err)
	}

	winacltest.GrantUsers(t, e.path())
	before, sddl := e.readRaw(), winacltest.ReadDACL(t, e.path()).SDDL
	e.rec.calls.Store(0)
	got, err := e.open()
	if got != nil {
		t.Error("过宽时不应返回 Store")
	}
	requireInsecureMessage(t, err, e.path())
	if n := e.rec.calls.Load(); n != 0 {
		t.Errorf("secrets.enc 过宽时不应运行 Argon2（%d 次）", n)
	}
	if string(e.readRaw()) != string(before) || winacltest.ReadDACL(t, e.path()).SDDL != sddl {
		t.Error("过宽的 secrets.enc 被改动了（内容或 DACL）")
	}
}

// 数据目录被放宽时，新建 secrets.enc 在写入密文之前就被拒绝：临时文件继承了过宽的 ACE，
// 不能先把密文落盘、再让下一次 Open 因同一原因失败。
func TestWriteRefusesWideDataDirWindows(t *testing.T) {
	e := newEnv(t)
	winacltest.GrantUsers(t, e.dir)
	_, err := e.open()
	if !errors.Is(err, ErrInsecurePermissions) {
		t.Fatalf("期望 ErrInsecurePermissions，实际 %v", err)
	}
	ents, rerr := os.ReadDir(e.dir)
	if rerr != nil || len(ents) != 0 {
		t.Errorf("被拒绝后数据目录里不应留下任何文件（含临时文件）: %v (%v)", ents, rerr)
	}
}

// openShareDelete 以允许共享删除 / 重命名的方式打开文件，这样测试能在句柄打开期间替换路径
// （os.Open 不带 FILE_SHARE_DELETE，打开期间重命名会失败）。
func openShareDelete(t *testing.T, path string) *os.File {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(h), path)
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// 校验的是已打开的句柄而不是路径：打开之后把路径换成另一个文件，结论仍然针对被打开的那个对象。
// 两个方向都要测——只测“合规 → 过宽”会放过“实现按路径重新查找”之外的另一种错法。
func TestCheckPrivateFileChecksOpenHandleNotPath(t *testing.T) {
	e := newEnv(t)
	root := filepath.Dir(e.dir)
	mk := func(name string, wide bool) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if wide {
			winacltest.GrantUsers(t, p)
		}
		return p
	}
	swap := func(path, replacement string) {
		t.Helper()
		if err := os.Rename(path, path+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, path); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("打开合规文件后路径被换成过宽文件", func(t *testing.T) {
		path := mk("good.txt", false)
		f := openShareDelete(t, path)
		swap(path, mk("wide-replacement.txt", true))
		if err := checkPrivateFile(path, f); err != nil {
			t.Fatalf("校验应针对已打开的合规文件而不是路径上的新文件: %v", err)
		}
		// 反向印证：同一路径现在确实是过宽的文件，按路径重新打开会被拒绝。
		g := openShareDelete(t, path)
		if err := checkPrivateFile(path, g); !errors.Is(err, ErrInsecurePermissions) {
			t.Fatalf("路径上的新文件是过宽的，重新打开应被拒绝: %v", err)
		}
	})
	t.Run("打开过宽文件后路径被换成合规文件", func(t *testing.T) {
		path := mk("wide.txt", true)
		f := openShareDelete(t, path)
		swap(path, mk("good-replacement.txt", false))
		err := checkPrivateFile(path, f)
		if !errors.Is(err, ErrInsecurePermissions) {
			t.Fatalf("校验应针对已打开的过宽文件而不是路径上的新文件: %v", err)
		}
	})
}

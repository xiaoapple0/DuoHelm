//go:build windows

package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/winacl"
	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

// 新数据目录由 Open 创建：受保护的私有 DACL，数据库文件继承它，并且能正常使用。
func TestOpenCreatesPrivateDataDirOnWindows(t *testing.T) {
	s, dir := openStore(t, options{migrations: emptyMigrations()})
	if err := winacl.CheckPrivateDir(dir); err != nil {
		t.Fatalf("新建的数据目录应通过校验: %v", err)
	}
	d := winacltest.ReadDACL(t, dir)
	if !d.Protected {
		t.Errorf("数据目录应设置 SE_DACL_PROTECTED: %s", d.Describe())
	}
	if slices.Contains(d.SIDs, winacltest.UsersSID) || len(d.SIDs) != 2 {
		t.Errorf("数据目录应只允许本人与 SYSTEM: %s", d.Describe())
	}
	if db := winacltest.ReadDACL(t, filepath.Join(dir, DBFileName)); slices.Contains(db.SIDs, winacltest.UsersSID) {
		t.Errorf("数据库文件应继承私有 DACL: %s", db.Describe())
	}
	execW(t, s, "CREATE TABLE t(x)")

	if _, err := s.OpenMarket(t.Context()); err != nil {
		t.Fatalf("OpenMarket: %v", err)
	}
	market := winacltest.ReadDACL(t, filepath.Join(dir, MarketDBFileName))
	if slices.Contains(market.SIDs, winacltest.UsersSID) || len(market.SIDs) != 2 {
		t.Errorf("行情库文件应继承私有 DACL（只允许本人与 SYSTEM）: %s", market.Describe())
	}
}

// 再次打开自己创建的数据目录（已存在分支）通过校验。
func TestReopenOwnDataDirOnWindows(t *testing.T) {
	dir := sandboxDir(t)
	if err := prepareDataDir(dir, currentUID()); err != nil {
		t.Fatal(err)
	}
	if err := prepareDataDir(dir, currentUID()); err != nil {
		t.Fatalf("已存在的私有目录应通过: %v", err)
	}
}

// 数据目录是 NTFS 目录联接时打开失败，联接目标的 DACL 不被修改。
func TestOpenRejectsJunctionDataDir(t *testing.T) {
	base := filepath.Dir(sandboxDir(t))
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	// 联接放在私有父目录里：它继承的 DACL 合规，所以只有“拒绝重解析点”这条防线能拦住它，不会因父目录 ACE 过宽而误通过。
	parent := filepath.Join(base, "parent")
	target := filepath.Join(base, "real")
	for _, d := range []string{parent, target} {
		if err := winacl.SetPrivateDir(d); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(parent, "duohelm")
	winacltest.MakeJunction(t, link, target)
	before := winacltest.ReadDACL(t, target)

	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeIrregular == 0 {
		t.Fatalf("前提：Go 的 Lstat 应把 Junction 报告为 ModeIrregular: %v (%v)", fi, err)
	}
	_, err := open(t.Context(), link, options{migrations: emptyMigrations()})
	if !errors.Is(err, ErrDataDir) {
		t.Fatalf("Junction 数据目录应返回 ErrDataDir: %v", err)
	}
	if after := winacltest.ReadDACL(t, target); after.SDDL != before.SDDL {
		t.Errorf("联接目标的 DACL 被修改了:\n前 %s\n后 %s", before.SDDL, after.SDDL)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Errorf("联接目标里不得被创建任何文件: %v (%v)", entries, err)
	}
}

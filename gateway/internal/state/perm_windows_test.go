//go:build windows

package state

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/internal/winacl"
	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

func TestCreatedDirAndFilesArePrivateDACL(t *testing.T) {
	s, dir := newStore(t)
	if err := winacl.CheckPrivateDir(dir); err != nil {
		t.Fatalf("新建的数据目录必须是私有 DACL: %v", err)
	}
	if _, err := s.LoadOrCreateIdentity(DefaultCommonName, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AddPeer(PairedKernel{Fingerprint: fpA, KernelID: "k", PairedAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConfig(DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{identityFile, peersFile, configFile} {
		d := winacltest.ReadDACL(t, filepath.Join(dir, name))
		if slices.Contains(d.SIDs, winacltest.UsersSID) || len(d.SIDs) != 2 {
			t.Errorf("%s 的 DACL 只应有当前用户与 SYSTEM，实际 %s", name, d.Describe())
		}
	}
}

func TestOpenRejectsWidenedDirAndJunction(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "gw")
	if err := winacl.SetPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	winacltest.GrantUsers(t, dir)
	if _, err := Open(dir); !errors.Is(err, ErrDataDir) || !errors.Is(err, winacl.ErrInsecure) {
		t.Errorf("被放宽的数据目录必须被拒绝: %v", err)
	}

	target := filepath.Join(sb.Root, "target")
	if err := winacl.SetPrivateDir(target); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(sb.Root, "junction")
	winacltest.MakeJunction(t, link, target)
	before := winacltest.ReadDACL(t, target)
	if _, err := Open(link); !errors.Is(err, ErrDataDir) {
		t.Errorf("目录联接必须被拒绝: %v", err)
	}
	if after := winacltest.ReadDACL(t, target); after.SDDL != before.SDDL {
		t.Error("拒绝目录联接时不得修改目标的权限")
	}
}

func TestWidenedStateFilesAreRejected(t *testing.T) {
	s, dir := newStore(t)
	if _, err := s.LoadOrCreateIdentity(DefaultCommonName, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AddPeer(PairedKernel{Fingerprint: fpA, KernelID: "k", PairedAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	winacltest.GrantUsers(t, filepath.Join(dir, identityFile))
	re, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := re.LoadOrCreateIdentity(DefaultCommonName, nil); !errors.Is(err, ErrCorrupt) || !errors.Is(err, winacl.ErrInsecure) {
		t.Errorf("DACL 被放宽的身份文件（含私钥）必须被拒绝: %v", err)
	}
	winacltest.GrantUsers(t, filepath.Join(dir, peersFile))
	if _, err := Open(dir); !errors.Is(err, ErrCorrupt) {
		t.Errorf("DACL 被放宽的白名单必须被拒绝: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, identityFile)); err != nil {
		t.Errorf("被拒绝的身份文件不得被删除: %v", err)
	}
}

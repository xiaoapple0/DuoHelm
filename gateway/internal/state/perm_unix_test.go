//go:build !windows

package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestPrepareDataDirRejectsWiderPermissionsWithoutChangingThem(t *testing.T) {
	sb := testsandbox.New(t)
	for _, mode := range []os.FileMode{0o755, 0o750, 0o770, 0o701, 0o500} {
		dir := filepath.Join(sb.Root, "d"+mode.String())
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); !errors.Is(err, ErrDataDir) {
			t.Errorf("%#o 应被拒绝: %v", mode, err)
		}
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%#o：权限不得被自动修改，现在是 %v (%v)", mode, fi.Mode().Perm(), err)
		}
		_ = os.Chmod(dir, 0o700)
	}
}

func TestPrepareDataDirRejectsForeignOwner(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "owned")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := prepareDataDir(dir, os.Getuid(), mkdirPrivate); err != nil {
		t.Fatalf("属主与权限都对应通过: %v", err)
	}
	if err := prepareDataDir(dir, os.Getuid()+1, mkdirPrivate); !errors.Is(err, ErrDataDir) {
		t.Errorf("属主不符应被拒绝: %v", err)
	}
}

func TestOpenRejectsSymlinkedDataDir(t *testing.T) {
	sb := testsandbox.New(t)
	target := filepath.Join(sb.Root, "real")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(sb.Root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	if _, err := Open(link); !errors.Is(err, ErrDataDir) {
		t.Errorf("符号链接数据目录应被拒绝: %v", err)
	}
	dangling := filepath.Join(sb.Root, "dangling")
	if err := os.Symlink(filepath.Join(sb.Root, "nowhere"), dangling); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	if _, err := Open(dangling); !errors.Is(err, ErrDataDir) {
		t.Errorf("悬空符号链接不得被当作“不存在”去创建: %v", err)
	}
}

func TestCreatedFilesAre0600(t *testing.T) {
	s, dir := newStore(t)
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
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s 权限 %#o，必须是 0600", name, fi.Mode().Perm())
		}
	}
}

func TestWidenedStateFilesAreRejectedNotRepaired(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(*Store) error
	}{
		{identityFile, func(s *Store) error { _, err := s.LoadOrCreateIdentity(DefaultCommonName, nil); return err }},
		{peersFile, func(s *Store) error { return s.AddPeer(PairedKernel{Fingerprint: fpA, KernelID: "k", PairedAtNs: 1}) }},
		{configFile, func(s *Store) error { return s.SaveConfig(DefaultConfig()) }},
	} {
		s, dir := newStore(t)
		if err := tc.make(s); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, tc.name)
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
		re, err := Open(dir)
		if tc.name == identityFile {
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			_, err = re.LoadOrCreateIdentity(DefaultCommonName, nil)
		}
		if !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s 权限被放宽到 0644 必须被拒绝（私钥与白名单不得在不可信权限下使用）: %v", tc.name, err)
		}
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o644 {
			t.Errorf("%s: 权限不得被自动修改", tc.name)
		}
	}
}

func TestSymlinkedStateFileIsRejected(t *testing.T) {
	s, dir := newStore(t)
	if err := s.AddPeer(PairedKernel{Fingerprint: fpA, KernelID: "k", PairedAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "elsewhere")
	if err := os.Rename(filepath.Join(dir, peersFile), real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, peersFile)); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	if _, err := Open(dir); !errors.Is(err, ErrCorrupt) {
		t.Errorf("符号链接形式的 peers.json 必须被拒绝: %v", err)
	}
}

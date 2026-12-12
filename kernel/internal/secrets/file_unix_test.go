//go:build !windows

package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// POSIX 上 secrets.enc 的权限宽于 0600 被拒绝（不自动修改）；0600 与更窄的 0400 通过。
func TestSecretsFilePermissions(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	e.mustSet(s, "k", "v")
	_ = s.Close()

	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660, 0o666} {
		if err := os.Chmod(e.path(), mode); err != nil {
			t.Fatal(err)
		}
		e.rec.calls.Store(0)
		got, err := e.open()
		if !errors.Is(err, ErrInsecurePermissions) || got != nil {
			t.Errorf("mode %#o: 期望 ErrInsecurePermissions，实际 %v", mode, err)
		}
		if n := e.rec.calls.Load(); n != 0 {
			t.Errorf("mode %#o: 权限过宽时不应运行 Argon2（%d 次）", mode, n)
		}
		fi, err := os.Stat(e.path())
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != mode {
			t.Errorf("权限被自动修改：%#o → %#o", mode, fi.Mode().Perm())
		}
	}
	for _, mode := range []os.FileMode{0o600, 0o400} {
		if err := os.Chmod(e.path(), mode); err != nil {
			t.Fatal(err)
		}
		s, err := e.open()
		if err != nil {
			t.Errorf("mode %#o 应通过：%v", mode, err)
			continue
		}
		_ = s.Close()
	}
}

// 新建与写入后的文件权限是 0600，不依赖 umask。
func TestCreatedFileIs0600(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	e.mustSet(s, "k", "v")
	fi, err := os.Stat(e.path())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("secrets.enc 权限 = %#o，期望 0600", fi.Mode().Perm())
	}
}

func TestPassphraseFilePermissions(t *testing.T) {
	e := newEnv(t)
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o666} {
		if err := os.Chmod(e.passFile, mode); err != nil {
			t.Fatal(err)
		}
		e.rec.calls.Store(0)
		if _, err := e.open(); !errors.Is(err, ErrInsecurePermissions) {
			t.Errorf("口令文件 mode %#o: 期望 ErrInsecurePermissions，实际 %v", mode, err)
		}
		if n := e.rec.calls.Load(); n != 0 {
			t.Errorf("口令文件权限过宽时不应运行 Argon2（%d 次）", n)
		}
	}
	if _, err := os.Lstat(e.path()); err == nil {
		t.Error("口令文件被拒绝后不应创建 secrets.enc")
	}
	if err := os.Chmod(e.passFile, 0o400); err != nil {
		t.Fatal(err)
	}
	e.mustOpen()
}

// 口令文件是符号链接时检查的是目标（句柄）的权限：指向 0644 的目标被拒绝，指向 0600 的目标通过。
func TestPassphraseSymlinkChecksTarget(t *testing.T) {
	e := newEnv(t)
	target := filepath.Join(filepath.Dir(e.passFile), "target.txt")
	if err := os.Rename(e.passFile, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, e.passFile); err != nil {
		t.Skipf("无法创建符号链接：%v", err)
	}
	e.mustOpen()
	if err := os.Remove(e.path()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.open(); !errors.Is(err, ErrInsecurePermissions) {
		t.Errorf("符号链接指向 0644 的目标: 期望 ErrInsecurePermissions，实际 %v", err)
	}
}

// secrets.enc 是符号链接或目录时拒绝（写入会用重命名替换它）；不当作“不存在”去创建。
func TestSecretsFileMustBeRegular(t *testing.T) {
	t.Run("符号链接", func(t *testing.T) {
		e := newEnv(t)
		other := filepath.Join(filepath.Dir(e.dir), "other.enc")
		if err := os.WriteFile(other, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, e.path()); err != nil {
			t.Skipf("无法创建符号链接：%v", err)
		}
		if _, err := e.open(); !errors.Is(err, ErrCorrupted) {
			t.Errorf("期望 ErrCorrupted，实际 %v", err)
		}
	})
	t.Run("悬空符号链接", func(t *testing.T) {
		e := newEnv(t)
		if err := os.Symlink(filepath.Join(e.dir, "nonexistent"), e.path()); err != nil {
			t.Skipf("无法创建符号链接：%v", err)
		}
		if _, err := e.open(); !errors.Is(err, ErrCorrupted) {
			t.Errorf("期望 ErrCorrupted（Lstat 看到链接本身，不是“不存在”），实际 %v", err)
		}
		if n := e.rec.calls.Load(); n != 0 {
			t.Errorf("不应运行 Argon2（%d 次）", n)
		}
	})
	t.Run("目录", func(t *testing.T) {
		e := newEnv(t)
		if err := os.Mkdir(e.path(), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := e.open(); !errors.Is(err, ErrCorrupted) {
			t.Errorf("期望 ErrCorrupted，实际 %v", err)
		}
	})
}

// 无法检查 secrets.enc（目录不可搜索）时状态未知：原样报错，不当作“不存在”去创建。
func TestUnknownStatIsNotTreatedAsMissing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受目录权限约束")
	}
	e := newEnv(t)
	s := e.mustOpen()
	_ = s.Close()
	before := e.readRaw()
	if err := os.Chmod(e.dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.dir, 0o700) })
	_, err := e.open()
	if err == nil {
		t.Fatal("期望报错")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Errorf("不应是“不存在”：%v", err)
	}
	_ = os.Chmod(e.dir, 0o700)
	if string(e.readRaw()) != string(before) {
		t.Error("文件被改动")
	}
}

// 校验的是已打开的句柄而不是路径：打开 0644 的文件后，把路径换成 0600 的另一个文件，结论仍然针对被打开的那个对象。
func TestCheckPrivateFileChecksOpenHandleNotPath(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "p.txt")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	replacement := filepath.Join(root, "r.txt")
	if err := os.WriteFile(replacement, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateFile(path, f); !errors.Is(err, ErrInsecurePermissions) {
		t.Fatalf("校验应针对已打开的 0644 文件而不是路径上的新文件: %v", err)
	}
}

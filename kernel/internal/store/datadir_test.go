package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// os.Mkdir 返回 os.ErrExist（并发创建者先建好了目录）时，prepareDataDir 只校验、不修改权限：
// 过宽的目录必须报 ErrDataDir，且权限保持原样。注入的 mkdir 先把目录建成“过宽”再返回 ErrExist，模拟并发创建者。
func TestPrepareDataDirErrExistDoesNotChangePermissions(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "raced")
	racer := func(path string) error {
		if err := os.Mkdir(path, 0o700); err != nil {
			return err
		}
		widenDir(t, path)
		return &os.PathError{Op: "mkdir", Path: path, Err: os.ErrExist}
	}
	err := prepareDataDirWith(dir, currentUID(), racer)
	if !errors.Is(err, ErrDataDir) {
		t.Fatalf("ErrExist 后目录过宽应报 ErrDataDir，得到 %v", err)
	}
	fi, statErr := os.Lstat(dir)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if checkErr := checkDirPerm(dir, fi, currentUID()); checkErr == nil {
		t.Errorf("过宽目录的权限被自动改回了合规状态（ErrExist 分支不应设权）")
	}
}

// 并发创建者建出的目录若本身合规，ErrExist 分支应当直接通过校验。
func TestPrepareDataDirErrExistAcceptsPrivateDir(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "raced-ok")
	racer := func(path string) error {
		if err := mkdirPrivate(path); err != nil {
			return err
		}
		return fmt.Errorf("simulated: %w", os.ErrExist)
	}
	if err := prepareDataDirWith(dir, currentUID(), racer); err != nil {
		t.Fatalf("并发创建者建的合规目录应通过: %v", err)
	}
}

// mkdir 返回其他错误时必须失败，不能当作“已存在”继续。
func TestPrepareDataDirMkdirFailureIsReported(t *testing.T) {
	sb := testsandbox.New(t)
	boom := errors.New("boom")
	err := prepareDataDirWith(filepath.Join(sb.Root, "x"), currentUID(), func(string) error { return boom })
	if !errors.Is(err, ErrDataDir) || !errors.Is(err, boom) {
		t.Fatalf("应报 ErrDataDir 并保留原因: %v", err)
	}
}

// 过宽的已存在数据目录经 Open 打开失败，并且不会被自动改权限（POSIX 与 Windows 都测）。
func TestOpenRejectsWidenedExistingDataDir(t *testing.T) {
	dir := sandboxDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	widenDir(t, dir)
	if _, err := open(t.Context(), dir, options{migrations: emptyMigrations()}); !errors.Is(err, ErrDataDir) {
		t.Fatalf("过宽的已存在目录应返回 ErrDataDir: %v", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if checkErr := checkDirPerm(dir, fi, currentUID()); checkErr == nil {
		t.Error("过宽目录被自动改回了合规状态")
	}
	if _, err := os.Stat(filepath.Join(dir, DBFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("校验失败时不得创建数据库文件: %v", err)
	}
}

//go:build !windows

package apistate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestWriteCreatesFileWith0600(t *testing.T) {
	dir := newDir(t)
	if err := Write(dir, goodState()); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("权限 = %#o，期望 0600", perm)
	}
}

func TestReadRejectsWiderPermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0o640, 0o604, 0o660, 0o644, 0o666, 0o700 | 0o007} {
		dir := newDir(t)
		if err := Write(dir, goodState()); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(Path(dir), mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(dir); !errors.Is(err, ErrInvalid) {
			t.Fatalf("权限 %#o err = %v，期望 ErrInvalid", mode, err)
		}
	}
	// 比 0600 更严格的权限（只读）是允许的：它不比 0600 宽。
	dir := newDir(t)
	if err := Write(dir, goodState()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(Path(dir), 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir); err != nil {
		t.Fatalf("0400 应被接受: %v", err)
	}
}

// 权限被改宽的文件仍然要能被它的写入者清理（Remove 不做权限检查）。
func TestRemoveIgnoresWidePermissions(t *testing.T) {
	dir := newDir(t)
	s := goodState()
	if err := Write(dir, s); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(Path(dir), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Remove(dir, s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(Path(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("文件应已删除: %v", err)
	}
}

// 并发读写：读者要么读到完整的某一版，要么（首次写入前）ErrNotRunning，不会读到半截文件。
// 只在 POSIX 上跑：Windows 上重命名的瞬间 Read 仍可能偶发共享冲突而返回错误，该行为已写进包注释的已知限制。
func TestConcurrentReadersNeverSeePartialFile(t *testing.T) {
	dir := newDir(t)
	if err := Write(dir, goodState()); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 1)
	report := func(err error) {
		select {
		case errs <- err:
		default:
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := Read(dir); err != nil {
				report(err)
				return
			}
		}
	}()
	for i := range 300 {
		s := goodState()
		s.PID = i + 1
		s.Token = tokenOf(byte(i))
		if err := Write(dir, s); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatalf("并发读取遇到错误（读到了半截文件？）: %v", err)
	default:
	}
}

// privateDir 在 POSIX 上不需要额外处理：状态文件的权限由 0600 保证，与数据目录的权限位无关。
func privateDir(_ testing.TB, base string) string { return base }

// 自定义文件名同样 0600 创建，权限被改宽后 ReadFile 拒绝（与 api.json 同一口径）。
func TestNamedFileUnixPermissions(t *testing.T) {
	dir := newDir(t)
	if err := WriteFile(dir, testGatewayName, goodState()); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, testGatewayName)
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("权限 = %#o，期望 0600", perm)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = ReadFile(dir, testGatewayName)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), testGatewayName) {
		t.Fatalf("err = %v，期望 ErrInvalid 且带文件名 %s", err, testGatewayName)
	}
}

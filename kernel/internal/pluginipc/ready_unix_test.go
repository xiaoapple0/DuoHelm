//go:build !windows

package pluginipc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// 符号链接与 FIFO 都不是普通文件：立即拒绝，且不会因为打开 FIFO 而阻塞。
func TestWaitReadyFileRejectsSymlinkAndFIFO(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("127.0.0.1:1"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("无法创建 FIFO: %v", err)
	}
	for name, p := range map[string]string{"符号链接": link, "FIFO": fifo} {
		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := WaitReadyFile(ctx, p, fastWait())
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, ErrInvalidReadyFile) {
				t.Errorf("%s 应返回 ErrInvalidReadyFile: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: 读取阻塞（打开了 FIFO？）", name)
		}
	}
}

func TestWriteReadyFileIs0600(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ready")
	if err := WriteReadyFile(p, "127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("权限 %#o，期望 0600", fi.Mode().Perm())
	}
}

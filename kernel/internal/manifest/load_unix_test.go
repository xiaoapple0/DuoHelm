//go:build unix

package manifest

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// 清单是 FIFO 时，os.Open 会在读之前永久阻塞；Load 必须在打开之前用 Lstat 拒绝它。
func TestLoadRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, FileName), 0o600); err != nil {
		t.Fatalf("创建 FIFO 失败：%v", err)
	}
	done := make(chan struct{})
	go func() {
		m, err := Load(dir)
		if err == nil || m != nil {
			t.Errorf("期望失败，实际 %+v, %v", m, err)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		// 解除阻塞：以读写方式打开 FIFO 会让挂起的 Open 返回，避免泄漏 goroutine 拖住测试进程。
		if f, err := os.OpenFile(filepath.Join(dir, FileName), os.O_RDWR, 0); err == nil {
			_ = f.Close()
		}
		<-done
		t.Fatal("Load 在 FIFO 上阻塞，没有在打开前拒绝非普通文件")
	}
}

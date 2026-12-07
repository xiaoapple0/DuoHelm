//go:build windows

package pluginipc

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// holdExclusive 以共享模式 0 打开文件：此时其他进程/句柄再打开会得到 ERROR_SHARING_VIOLATION，
// 与 Windows 上插件刚 os.replace 完或杀毒软件扫描时的冲突一致。返回释放函数。
func holdExclusive(t *testing.T, p string) func() {
	t.Helper()
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("独占打开: %v", err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_ = windows.CloseHandle(h)
		}
	}
	t.Cleanup(release)
	return release
}

// 共享锁冲突是短暂的：重试直到锁释放并读到内容。
func TestWaitReadyFileRetriesWindowsSharingViolation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ready")
	if err := WriteReadyFile(p, "127.0.0.1:777"); err != nil {
		t.Fatal(err)
	}
	// 先确认冲突是真实存在的，否则下面的重试测试没有意义。
	release := holdExclusive(t, p)
	if _, err := readReadyFile(p); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("前提不成立：独占持有时应得到 ERROR_SHARING_VIOLATION，得到 %v", err)
	}
	time.AfterFunc(150*time.Millisecond, release)
	got, err := WaitReadyFile(ctxMillis(t, 10_000), p, fastWait())
	if err != nil {
		t.Fatalf("应在锁释放后读到内容: %v", err)
	}
	if got != "127.0.0.1:777" {
		t.Fatalf("端点 %q", got)
	}
}

// 冲突一直不消失时受 ctx 约束，错误里带最后一次读取错误。
func TestWaitReadyFileSharingViolationIsBoundedByContext(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ready")
	if err := WriteReadyFile(p, "127.0.0.1:777"); err != nil {
		t.Fatal(err)
	}
	holdExclusive(t, p)
	_, err := WaitReadyFile(ctxMillis(t, 200), p, fastWait())
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "最后一次读取错误") {
		t.Fatalf("应在 ctx 超时后返回并带上最后一次读取错误: %v", err)
	}
}

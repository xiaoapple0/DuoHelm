//go:build windows

package pluginipc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	// 释放函数会同时被定时器协程与 t.Cleanup 调用：sync.Once 保证只关闭一次句柄且无数据竞争
	// （重复关闭句柄在 Windows 上可能误关已被复用的其他句柄）。
	var once sync.Once
	release := func() { once.Do(func() { _ = windows.CloseHandle(h) }) }
	t.Cleanup(release)
	return release
}

// transientThenReal 返回一个读取函数：前 n 次返回 werr（形态与 os.Open 失败时的 *PathError 相同），之后走真实读取。
func transientThenReal(n int, calls *int, werr error) func(string) (string, error) {
	return func(p string) (string, error) {
		*calls++
		if *calls <= n {
			return "", &os.PathError{Op: "open", Path: p, Err: werr}
		}
		return readReadyFile(p)
	}
}

// 确定性版本：不依赖操作系统是否真的执行共享模式（CI 的 Windows 磁盘上 share=0 的独占持有并不总能挡住 os.Open）。
func TestWaitReadyFileRetriesInjectedSharingViolation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ready")
	if err := WriteReadyFile(p, "127.0.0.1:777"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	got, err := waitReadyFile(ctxMillis(t, 10_000), p, fastWait(), transientThenReal(5, &calls, windows.ERROR_SHARING_VIOLATION))
	if err != nil || got != "127.0.0.1:777" {
		t.Fatalf("应在冲突消失后读到内容: %q, %v", got, err)
	}
	if calls != 6 {
		t.Fatalf("读取次数 = %d，期望 6（5 次冲突 + 1 次成功）", calls)
	}
}

func TestWaitReadyFileInjectedSharingViolationIsBoundedByContext(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ready")
	calls := 0
	_, err := waitReadyFile(ctxMillis(t, 200), p, fastWait(), transientThenReal(1<<30, &calls, windows.ERROR_SHARING_VIOLATION))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "最后一次读取错误") {
		t.Fatalf("应在 ctx 超时后返回并带上最后一次读取错误: %v", err)
	}
	if calls < 2 {
		t.Fatalf("应当重试，读取次数 = %d", calls)
	}
}

// requireRealSharingViolation 在当前文件系统不执行共享模式时跳过依赖真实文件锁的测试（上面的注入版本已确定性覆盖重试语义）。
func requireRealSharingViolation(t *testing.T, p string) {
	t.Helper()
	if _, err := readReadyFile(p); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Skipf("当前文件系统没有对 share=0 的独占持有返回 ERROR_SHARING_VIOLATION（得到 %v），跳过真实文件锁测试", err)
	}
}

// 共享锁冲突是短暂的：重试直到锁释放并读到内容（真实文件锁版本）。
func TestWaitReadyFileRetriesWindowsSharingViolation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ready")
	if err := WriteReadyFile(p, "127.0.0.1:777"); err != nil {
		t.Fatal(err)
	}
	release := holdExclusive(t, p)
	requireRealSharingViolation(t, p)
	// 定时器在测试结束前必须停掉；回调与 t.Cleanup 里的 release 由 sync.Once 串行化。
	timer := time.AfterFunc(150*time.Millisecond, release)
	t.Cleanup(func() { timer.Stop() })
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
	requireRealSharingViolation(t, p)
	_, err := WaitReadyFile(ctxMillis(t, 200), p, fastWait())
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "最后一次读取错误") {
		t.Fatalf("应在 ctx 超时后返回并带上最后一次读取错误: %v", err)
	}
}

// 三种瞬态错误都会重试；非瞬态错误立即原样返回、不重试。
func TestWaitReadyFileTransientErrorClasses(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		wantRetry bool
	}{
		"ERROR_SHARING_VIOLATION": {windows.ERROR_SHARING_VIOLATION, true},
		"ERROR_LOCK_VIOLATION":    {windows.ERROR_LOCK_VIOLATION, true},
		"ERROR_ACCESS_DENIED":     {windows.ERROR_ACCESS_DENIED, true},
		"ERROR_INVALID_DATA":      {windows.ERROR_INVALID_DATA, false},
		"ERROR_NOT_SUPPORTED":     {windows.ERROR_NOT_SUPPORTED, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "ready")
			if err := WriteReadyFile(p, "127.0.0.1:777"); err != nil {
				t.Fatal(err)
			}
			calls := 0
			got, err := waitReadyFile(ctxMillis(t, 10_000), p, fastWait(), transientThenReal(3, &calls, tc.err))
			if tc.wantRetry {
				if err != nil || got != "127.0.0.1:777" || calls != 4 {
					t.Fatalf("应重试到成功: %q, %v, 读取 %d 次", got, err, calls)
				}
				return
			}
			if !errors.Is(err, tc.err) || calls != 1 {
				t.Fatalf("非瞬态错误应立即返回且不重试: %v, 读取 %d 次", err, calls)
			}
		})
	}
}

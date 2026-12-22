//go:build windows

package daemonctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// Windows 脱离标志的构造：先带 breakaway，再回退不带 breakaway；两者都有 DETACHED_PROCESS 与 CREATE_NEW_PROCESS_GROUP。
// 数值直接取 Win32 文档（DETACHED_PROCESS 0x8、CREATE_NEW_PROCESS_GROUP 0x200、CREATE_BREAKAWAY_FROM_JOB 0x01000000），不引用被测常量。
func TestDetachAttemptsWindowsFlags(t *testing.T) {
	a := detachAttempts()
	if len(a) != 2 {
		t.Fatalf("方案数 = %d，期望 2（带 breakaway、不带 breakaway）", len(a))
	}
	if got, want := a[0].attr.CreationFlags, uint32(0x8|0x200|0x01000000); got != want {
		t.Errorf("第一种方案标志 = %#x，期望 %#x", got, want)
	}
	if got, want := a[1].attr.CreationFlags, uint32(0x8|0x200); got != want {
		t.Errorf("第二种方案标志 = %#x，期望 %#x", got, want)
	}
	if a[0].fallback == nil || a[1].fallback != nil {
		t.Error("只有带 breakaway 的方案可以回退，最后一种方案不得再回退")
	}
}

// 只有 ERROR_ACCESS_DENIED 才触发回退（os/exec 把错误码包在 *PathError 里），其他启动错误不回退。
func TestBreakawayFallbackOnlyOnAccessDenied(t *testing.T) {
	fallback := detachAttempts()[0].fallback
	wrap := func(e error) error { return &os.PathError{Op: "fork/exec", Path: "duohelm.exe", Err: e} }
	if !fallback(wrap(windows.ERROR_ACCESS_DENIED)) {
		t.Error("ERROR_ACCESS_DENIED 应触发回退")
	}
	for _, e := range []error{windows.ERROR_FILE_NOT_FOUND, windows.ERROR_PATH_NOT_FOUND, windows.ERROR_BAD_EXE_FORMAT, errors.New("其他")} {
		if fallback(wrap(e)) {
			t.Errorf("%v 不应触发回退", e)
		}
	}
}

// holdInvalidState 写入一份无效的 api.json 并打开它（不带 FILE_SHARE_DELETE，与 apistate.Read 的打开方式一致），返回持有的句柄。
func holdInvalidState(t *testing.T, dir string) *os.File {
	t.Helper()
	if err := os.WriteFile(apistate.Path(dir), []byte("损坏内容"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(apistate.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func alwaysInvalid(string) (apistate.State, error) { return apistate.State{}, apistate.ErrInvalid }

func backupsIn(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(apistate.Path(dir) + ".corrupt-*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// 无效的 api.json 正被别的进程读取时，备份必须等对方放手后成功，而不是让 Ensure 报“备份失败”。
func TestBackupInvalidRetriesWhileFileHeldOpen(t *testing.T) {
	dir := newEnv(t)
	f := holdInvalidState(t, dir)
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(300 * time.Millisecond)
		_ = f.Close()
	}()
	t.Cleanup(func() { <-released })
	moved, err := backupInvalid(context.Background(), dir, time.Now(), alwaysInvalid)
	if err != nil || moved == "" {
		t.Fatalf("backupInvalid = %q, %v；期望读取方放手后备份成功", moved, err)
	}
	if got, err := os.ReadFile(moved); err != nil || string(got) != "损坏内容" {
		t.Fatalf("备份内容 = %q, %v", got, err)
	}
}

// 读取方一直不放手：超过上限返回共享冲突；ctx 先结束则返回 ctx 的错误。两种情况都不移动文件。
func TestBackupInvalidRetryIsBounded(t *testing.T) {
	old := backupRetryWindow
	t.Cleanup(func() { backupRetryWindow = old })
	dir := newEnv(t)
	holdInvalidState(t, dir)

	backupRetryWindow = 200 * time.Millisecond
	if moved, err := backupInvalid(context.Background(), dir, time.Now(), alwaysInvalid); moved != "" || !apistate.IsSharingConflict(err) {
		t.Errorf("backupInvalid = %q, %v；期望共享冲突错误", moved, err)
	}

	backupRetryWindow = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if moved, err := backupInvalid(ctx, dir, time.Now(), alwaysInvalid); moved != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("backupInvalid = %q, %v；期望 ctx 超时", moved, err)
	}
	if _, err := os.Stat(apistate.Path(dir)); err != nil {
		t.Errorf("文件应仍在原处: %v", err)
	}
	if m := backupsIn(t, dir); len(m) != 0 {
		t.Errorf("不应产生备份: %v", m)
	}
}

// 重试期间并发的另一个 Ensure 换上了有效的状态文件：必须重新确认并放弃备份，不能把有效的新文件移走。
func TestBackupInvalidRechecksBeforeEachRetry(t *testing.T) {
	dir := newEnv(t)
	f := holdInvalidState(t, dir)
	released := make(chan struct{})
	t.Cleanup(func() { <-released })
	reads := 0
	read := func(string) (apistate.State, error) {
		reads++
		if reads == 1 {
			// 首次复核仍无效，随后的改名因句柄被持有而冲突；稍后放手，若实现只重试改名，就会在放手后把文件移走。
			go func() {
				defer close(released)
				time.Sleep(100 * time.Millisecond)
				_ = f.Close()
			}()
			return apistate.State{}, apistate.ErrInvalid
		}
		return apistate.State{}, nil
	}
	moved, err := backupInvalid(context.Background(), dir, time.Now(), read)
	if moved != "" || !errors.Is(err, errStateReplaced) {
		t.Fatalf("backupInvalid = %q, %v；期望 errStateReplaced", moved, err)
	}
	if m := backupsIn(t, dir); len(m) != 0 {
		t.Fatalf("有效的新文件不应被移走: %v", m)
	}
}

//go:build windows

package daemonctl

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/windows"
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

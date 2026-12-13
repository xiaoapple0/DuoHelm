//go:build unix

package daemonctl

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// POSIX 脱离方案只有 Setsid 一种，且没有回退。
func TestDetachAttemptsUnixSetsid(t *testing.T) {
	a := detachAttempts()
	if len(a) != 1 || a[0].attr == nil || !a[0].attr.Setsid || a[0].fallback != nil {
		t.Fatalf("detachAttempts = %+v，期望只有 Setsid 一种且不回退", a)
	}
}

// 真实拉起：daemon 是自己新会话的领头进程（会话 ID 等于它的 PID），且与外壳（测试进程）不在同一会话。
func TestEnsureStartsDaemonInNewSession(t *testing.T) {
	dir := newEnv(t)
	res, err := Ensure(context.Background(), testOptions(t, dir, "--helper-mode=serve"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, sidMarkerPrefix+strconv.Itoa(res.State.PID)))
	if err != nil {
		t.Fatalf("helper 没有记录会话 ID: %v", err)
	}
	sid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	mine, err := unix.Getsid(0)
	if err != nil {
		t.Fatal(err)
	}
	if sid != res.State.PID {
		t.Errorf("daemon 的会话 ID = %d，期望等于它自己的 PID %d（Setsid 后是会话领头进程）", sid, res.State.PID)
	}
	if sid == mine {
		t.Errorf("daemon 与外壳在同一会话 %d，没有脱离", sid)
	}
}

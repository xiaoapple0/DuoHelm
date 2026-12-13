package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestRealDuohelmCLIFlow 用真实构建出的 duohelm 跑 CLI 全流程（需要 P9_DUOHELM_BIN 指向它；未设置时跳过——
// 假内核的单元测试已覆盖判定逻辑，这条用例负责证明探针期望的输出文案与真实二进制一致）。
// daemon 与全部 CLI 子进程都在用例结束前退出；数据目录在 t.TempDir() 里，不碰真实用户目录。
func TestRealDuohelmCLIFlow(t *testing.T) {
	bin := os.Getenv("P9_DUOHELM_BIN")
	if bin == "" {
		t.Skip("未设置 P9_DUOHELM_BIN：不运行真实二进制的端到端用例")
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	base := filepath.Join(t.TempDir(), "p9")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	makePrivateOnWindows(t, base)
	d, dataDir, _, err := bringUp(ctx, bin, base)
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			d.kill()
		}
	}()

	emptyDir := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rep := &report{}
	raw := func(args ...string) cmdResult { return runCmd(ctx, cmdTimeout, nil, nil, bin, args...) }
	out := runCLIFlow(raw, cliRunner(ctx, bin, dataDir, cmdTimeout), cliRunner(ctx, bin, emptyDir, cmdTimeout), rep)
	jqChecks(ctx, config{}, rep, out)
	for _, r := range rep.results {
		if r.Status == fail {
			t.Errorf("%s %s：%s", r.ID, r.Title, r.Detail)
		} else {
			t.Logf("%s %s %s", r.Status, r.ID, r.Detail)
		}
	}
	for name, doc := range out.jsonOut {
		t.Logf("--json %s:\n%s", name, doc)
	}
	if len(out.statusMs) != statusRepeats {
		t.Errorf("耗时样本 %d 个", len(out.statusMs))
	}

	code, err := d.stop(daemonStopWait)
	stopped = true
	if runtime.GOOS == "windows" {
		return // Windows 不能向进程发 SIGTERM：有序停机只在 Linux 上验证
	}
	if err != nil || code != 0 {
		t.Errorf("SIGTERM 后应以退出码 0 有序停机：code=%d err=%v 日志=%s", code, err, d.logTail(400))
	}
}

// makePrivateOnWindows 在 Windows 上去掉目录从父目录继承的 ACL，只留当前用户与 SYSTEM：daemon 的数据目录要求仅本人可访问，
// 而 t.TempDir() 继承了用户临时目录上更宽的权限。其他平台 0700 已足够。
func makePrivateOnWindows(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		return
	}
	user := os.Getenv("USERNAME")
	out, err := exec.Command("icacls", dir, "/inheritance:r", "/grant:r", user+":(OI)(CI)F", "SYSTEM:(OI)(CI)F").CombinedOutput()
	if err != nil {
		t.Fatalf("icacls: %v: %s", err, out)
	}
}

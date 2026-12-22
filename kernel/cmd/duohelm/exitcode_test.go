package main

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// 真实二进制的 daemon 退出码：数据目录被占用时是 ExitDataDirLocked（桌面外壳据此继续等待持有者就绪），
// 其他运行期错误仍是 1、用法错误仍是 2。
func TestDaemonExitCodes(t *testing.T) {
	bin, _ := e2eBinaries(t) // 必须在 testsandbox.New 之前：构建需要宿主的 Go 环境
	sb := testsandbox.New(t)
	held := filepath.Join(sb.Root, "held")
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: held})

	for _, tc := range []struct {
		name       string
		args       []string
		want       int
		wantStderr string
	}{
		{"数据目录被占用", []string{"--data-dir", held, "--plugins-dir", t.TempDir()}, apistate.ExitDataDirLocked, "已被另一个 duohelm 进程使用"},
		{"插件目录不存在", []string{"--data-dir", filepath.Join(sb.Root, "other"), "--plugins-dir", filepath.Join(sb.Root, "missing")}, 1, "missing"},
		{"缺少插件目录参数", []string{"--data-dir", filepath.Join(sb.Root, "other")}, 2, "--plugins-dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), e2eCmdTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, append([]string{"daemon"}, tc.args...)...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err := cmd.Run()
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("daemon 应以非零退出码退出: %v", err)
			}
			if got := ee.ExitCode(); got != tc.want {
				t.Errorf("退出码 = %d，期望 %d；stderr: %s", got, tc.want, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr 应包含 %q: %s", tc.wantStderr, stderr.String())
			}
		})
	}
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
}

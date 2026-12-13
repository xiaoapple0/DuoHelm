package main

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/cli"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

func TestRunVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"--version"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(--version) 返回错误: %v", err)
	}
	if got, want := stdout.String(), "duohelm dev\n"; got != want {
		t.Errorf("run(--version) 输出 = %q, 期望 %q", got, want)
	}
}

// 无参数、未知参数与多余参数都必须报错且不向 stdout 输出，
// 避免调用方把一条错误当成版本信息解析。
func TestRunRejectsUnsupportedArgs(t *testing.T) {
	cases := map[string][]string{
		"无参数":       nil,
		"未知参数":      {"--bogus"},
		"版本后多参数":    {"--version", "extra"},
		"未知子命令":     {"serve"},
		"daemon 在后": {"--version", "daemon"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := run(context.Background(), args, &stdout, &stderr)
			if err == nil {
				t.Fatalf("run(%q) 期望返回错误, 实际为 nil", args)
			}
			var u *usageError
			if !errors.As(err, &u) {
				t.Errorf("run(%q) 的错误应是 usageError（退出码 2），实际 %T: %v", args, err, err)
			}
			if stdout.Len() != 0 {
				t.Errorf("run(%q) 出错时 stdout 应为空, 实际 %q", args, stdout.String())
			}
		})
	}
}

// duohelm tui 必须真正接入 kernel/tui：没有状态文件（内核未运行）时由拨号报 ErrNotRunning（退出码 3），
// 而不是“终端界面未接入这个构建”的运行期错误（退出码 1）。
func TestRunTUIIsWired(t *testing.T) {
	testsandbox.New(t)
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"--data-dir", t.TempDir(), "tui"}, &stdout, &stderr)
	if !errors.Is(err, client.ErrNotRunning) {
		t.Fatalf("run(tui) = %v，期望 client.ErrNotRunning", err)
	}
	if code := cli.ExitCode(err); code != 3 {
		t.Errorf("退出码 = %d，期望 3", code)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout 应为空，实际 %q", stdout.String())
	}
}

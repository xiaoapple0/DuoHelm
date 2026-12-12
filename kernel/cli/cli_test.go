package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/kernel/client"
)

func TestVersion(t *testing.T) {
	r := exec(t, Env{Version: "9.9"}, "--version")
	if r.err != nil || r.code != 0 || r.stdout != "duohelm 9.9\n" || r.stderr != "" {
		t.Errorf("--version = %+v", r)
	}
}

// 无参数、未知参数、多余参数、未知子命令与参数个数错误都是用法错误（退出码 2），且不向 stdout 输出。
func TestUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"无参数":                  nil,
		"未知全局参数":               {"--bogus"},
		"版本后多参数":               {"--version", "extra"},
		"未知子命令":                {"serve"},
		"daemon 在后":            {"--version", "daemon"},
		"status 多余位置参数":        {"status", "extra"},
		"status 未知参数":          {"status", "--bogus"},
		"status 的 --version":   {"status", "--version"},
		"tui 多余位置参数":           {"tui", "extra"},
		"--json 带值":            {"--json=maybe", "status"},
		"daemon 前写 --data-dir": {"--data-dir", "x", "daemon", "--plugins-dir", "p"},
		"daemon 前写 --json":     {"--json", "daemon"},
		"daemon 前写等号形式":        {"--data-dir=x", "daemon"},
		"空白数据目录":               {"--data-dir", "  ", "status"},
		"显式空串数据目录":             {"--data-dir", "", "status"},
		"等号空串数据目录":             {"--data-dir=", "status"},
		"tui 显式空串数据目录":         {"--data-dir=", "tui"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			called := false
			env := Env{
				RunDaemon: func(context.Context, []string, io.Writer) error { called = true; return nil },
				RunTUI:    func(context.Context, client.Options) error { called = true; return nil },
			}
			r := exec(t, env, args...)
			var u *UsageError
			if !errors.As(r.err, &u) || r.code != 2 {
				t.Fatalf("Execute(%q) = %v（退出码 %d），期望 UsageError 与退出码 2", args, r.err, r.code)
			}
			if r.stdout != "" {
				t.Errorf("用法错误时 stdout 应为空，实际 %q", r.stdout)
			}
			if called {
				t.Error("用法错误不应调用 daemon / tui 钩子")
			}
		})
	}
}

// args 为 nil 与空切片都必须是真正的“无参数”：cobra 的 SetArgs(nil) 等于没设置，ExecuteC 会改读宿主进程的 os.Args[1:]。
// 这里把宿主 os.Args 换成一个合法的 --version，若泄漏就会成功打印版本而不是报“缺少子命令”。
// 修改全局 os.Args，本包测试不并行（不得加 t.Parallel）。
func TestNoArgsIsMissingSubcommand(t *testing.T) {
	saved := os.Args
	t.Cleanup(func() { os.Args = saved })
	os.Args = []string{"duohelm", "--version"}
	for name, args := range map[string][]string{"nil": nil, "空切片": {}} {
		t.Run(name, func(t *testing.T) {
			r := exec(t, Env{Version: "9.9"}, args...)
			var u *UsageError
			if !errors.As(r.err, &u) || r.code != 2 || !strings.Contains(r.err.Error(), "缺少子命令") || r.stdout != "" {
				t.Fatalf("无参数 = %v（退出码 %d，stdout %q），期望 UsageError「缺少子命令」", r.err, r.code, r.stdout)
			}
		})
	}
}

func TestDaemonBeforeGlobalFlagHint(t *testing.T) {
	r := exec(t, Env{RunDaemon: func(context.Context, []string, io.Writer) error { return nil }}, "--data-dir", "x", "daemon")
	if r.err == nil || !strings.Contains(r.err.Error(), "请把参数写在 daemon 之后") {
		t.Errorf("提示应说明把参数写在 daemon 之后: %v", r.err)
	}
}

// daemon 之后的参数原样交给钩子，cobra 不解析、不吞掉任何一个（包括它自己认识的 --help、--version、--json）。
func TestDaemonArgsPassThrough(t *testing.T) {
	cases := [][]string{
		nil,
		{"--plugins-dir", "p", "--api=false"},
		{"--help"},
		{"-h"},
		{"--version"},
		{"--json", "--data-dir", "d", "--plugins-dir", "p"},
		{"--plugins-dir", "daemon"},
		{"--", "x"},
		{"status"},
	}
	for _, rest := range cases {
		var got []string
		var gotStderr io.Writer
		env := Env{RunDaemon: func(_ context.Context, args []string, stderr io.Writer) error {
			got, gotStderr = args, stderr
			return nil
		}}
		r := exec(t, env, append([]string{"daemon"}, rest...)...)
		if r.err != nil {
			t.Errorf("daemon %q: %v", rest, r.err)
			continue
		}
		if len(rest) == 0 && len(got) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, rest) {
			t.Errorf("daemon 参数 = %q，期望原样 %q", got, rest)
		}
		if gotStderr == nil {
			t.Error("钩子应拿到 stderr")
		}
	}
}

func TestDaemonErrorsMapToExitCodes(t *testing.T) {
	plain := errors.New("boom")
	cases := []struct {
		name string
		hook func(context.Context, []string, io.Writer) error
		want int
	}{
		{"成功", func(context.Context, []string, io.Writer) error { return nil }, 0},
		{"用法错误", func(context.Context, []string, io.Writer) error { return Usagef("bad") }, 2},
		{"包装的用法错误", func(context.Context, []string, io.Writer) error { return errors.Join(plain, Usagef("bad")) }, 2},
		{"运行期错误", func(context.Context, []string, io.Writer) error { return plain }, 1},
		{"未接入", nil, 1},
	}
	for _, tc := range cases {
		r := exec(t, Env{RunDaemon: tc.hook}, "daemon")
		if r.code != tc.want {
			t.Errorf("%s: 退出码 %d，期望 %d（%v）", tc.name, r.code, tc.want, r.err)
		}
	}
}

func TestExitCode(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{nil, 0},
		{errors.New("x"), 1},
		{Usagef("x"), 2},
		{client.ErrNotRunning, 3},
		{client.ErrStateInvalid, 3},
		{client.ErrUnauthenticated, 3},
		{&client.Error{Kind: client.ErrNotRunning, Msg: "m"}, 3},
		{client.ErrStreamIdle, 1},
		{context.Canceled, 1},
	}
	for _, tc := range cases {
		if got := ExitCode(tc.err); got != tc.want {
			t.Errorf("ExitCode(%v) = %d，期望 %d", tc.err, got, tc.want)
		}
	}
}

func TestTUIHook(t *testing.T) {
	t.Run("未接入是运行期错误", func(t *testing.T) {
		r := exec(t, Env{}, "tui")
		if r.code != 1 || r.err == nil {
			t.Errorf("tui = %+v", r)
		}
	})
	t.Run("接入后收到数据目录与客户端类型", func(t *testing.T) {
		var got client.Options
		clk := fixedClock{testNow}
		r := exec(t, Env{Clock: clk, RunTUI: func(_ context.Context, o client.Options) error { got = o; return nil }}, "--data-dir", "somewhere", "tui")
		if r.err != nil {
			t.Fatal(r.err)
		}
		if got.DataDir != "somewhere" || got.ClientType != client.TypeTUI || got.Clock != client.Clock(clk) {
			t.Errorf("RunTUI 收到 %+v", got)
		}
	})
	t.Run("钩子的错误按类别映射退出码", func(t *testing.T) {
		r := exec(t, Env{RunTUI: func(context.Context, client.Options) error { return client.ErrNotRunning }}, "tui")
		if r.code != 3 {
			t.Errorf("退出码 = %d，期望 3", r.code)
		}
	})
}

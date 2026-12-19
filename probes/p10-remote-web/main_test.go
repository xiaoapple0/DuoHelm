package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain 让测试二进制兼任“假 duohelm”：被当作被测二进制调用（第一个参数是子命令而不是 -test.* 标志）时立即以非零退出，
// 否则 `go test` 二进制会把子命令当位置参数、递归地重跑整个测试集。
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		_, _ = os.Stderr.WriteString("fake duohelm: 拒绝运行 " + os.Args[1] + "\n")
		os.Exit(3)
	}
	os.Exit(m.Run())
}

func TestRunRejectsBadArguments(t *testing.T) {
	dir := t.TempDir()
	notFile := dir // 目录不是普通文件
	cases := map[string][]string{
		"缺少 -duohelm": {},
		"多余的位置参数":     {"-duohelm", os.Args[0], "extra"},
		"二进制不存在":      {"-duohelm", filepath.Join(dir, "nope")},
		"二进制是目录":      {"-duohelm", notFile},
		"超时非正":        {"-duohelm", os.Args[0], "-timeout", "0s"},
		"未知参数":        {"-no-such-flag"},
	}
	for name, args := range cases {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 {
			t.Errorf("%s：退出码 = %d，期望 2（stderr=%q）", name, code, errb.String())
		}
	}
}

// 假的 duohelm（测试二进制自己）不是合法内核：daemon 起不来，探针必须判 FAIL（退出码 1），而不是静默通过。
func TestRunFailsWhenDaemonCannotStart(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	summary := filepath.Join(t.TempDir(), "summary.md")
	var out, errb bytes.Buffer
	code := run([]string{"-duohelm", exe, "-timeout", "20s", "-summary", summary}, &out, &errb)
	if code != 1 {
		t.Fatalf("退出码 = %d，期望 1\nstdout=%s\nstderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "setup.daemon-up") || !strings.Contains(out.String(), "FAIL") {
		t.Errorf("输出里应有 setup.daemon-up 的 FAIL：%s", out.String())
	}
	b, err := os.ReadFile(summary)
	if err != nil || !strings.Contains(string(b), "探针 P10") {
		t.Errorf("summary 没有写出：%v %q", err, b)
	}
}

func TestAppendSummaryAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.md")
	if err := os.WriteFile(path, []byte("existing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := &report{}
	rep.add("x.y", "标题", pass, "")
	if err := appendSummary(path, rep, "T"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(b), "existing\n") || !strings.Contains(string(b), "x.y") {
		t.Errorf("summary 应追加而不是覆盖：%q", b)
	}
	if err := appendSummary(filepath.Join(t.TempDir(), "no", "dir", "s.md"), rep, "T"); err == nil {
		t.Error("写不进去应返回错误")
	}
}

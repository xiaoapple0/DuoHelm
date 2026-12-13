package main

import (
	"bytes"
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("P9_TEST_HELPER"); mode != "" {
		helperMain(mode)
		return
	}
	os.Exit(m.Run())
}

func TestParseTerms(t *testing.T) {
	got, err := parseTerms("xterm-256color, vt100,dumb")
	if err != nil || strings.Join(got, "|") != "xterm-256color|vt100|dumb" {
		t.Fatalf("parseTerms = %v, %v", got, err)
	}
	for _, bad := range []string{"", "a b", "x;rm -rf", "$(id)", "a,a", "-x", "a,,b", strings.Repeat("a", 40)} {
		if _, err := parseTerms(bad); err == nil {
			t.Errorf("parseTerms(%q) 应当失败：TERM 会被拼进窗格里键入的命令行", bad)
		}
	}
}

// TestRunUsageErrors：参数不合法一律退出码 2 且不运行任何检查。
func TestRunUsageErrors(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]string{
		"缺 -duohelm":              {},
		"未知 -phase":               {"-duohelm", self, "-phase", "x"},
		"-duohelm 不存在":            {"-duohelm", self + ".missing"},
		"-duohelm 是目录":            {"-duohelm", t.TempDir()},
		"非法 TERM":                 {"-duohelm", self, "-terms", "a;b"},
		"require 不在 terms 里":      {"-duohelm", self, "-terms", "dumb", "-require-terms", "vt100"},
		"非法主机":                    {"-duohelm", self, "-ssh-host", "a b"},
		"多余参数":                    {"-duohelm", self, "extra"},
		"未知标志":                    {"-duohelm", self, "-bogus"},
		"-require-terms 含非法 TERM": {"-duohelm", self, "-require-terms", "a;b"},
	}
	for name, args := range cases {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 {
			t.Errorf("%s：退出码 %d，期望 2；stderr=%q", name, code, errb.String())
		}
		if out.Len() != 0 {
			t.Errorf("%s：参数错误时 stdout 必须为空，实际 %q", name, out.String())
		}
	}
}

// TestRunRefusesNonLinux：非 Linux 上（读不了 /proc，也没有 sshd 语义）必须以用法错误拒绝，而不是跑出一堆假结果。
func TestRunRefusesNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("只在非 Linux 上有意义")
	}
	self, _ := os.Executable()
	var out, errb bytes.Buffer
	if code := run([]string{"-duohelm", self}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "只能在 Linux") {
		t.Fatalf("code=%d stderr=%q", code, errb.String())
	}
}

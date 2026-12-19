package update

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCheckVersionOutputMatchesWholeTokensOnly(t *testing.T) {
	for out, wantOK := range map[string]bool{
		"duohelm 1.2.0\n":             true,
		"1.2.0":                       true,
		"duohelm v1.2.0":              true,
		"duohelm   1.2.0   (abc)\r\n": true,
		"duohelm 1.2.01":              false,
		"duohelm 11.2.0":              false,
		"duohelm 1.2.0-rc.1":          false,
		"duohelm 1.2.0+build5":        false,
		"duohelm 1.2":                 false,
		"duohelm vv1.2.0":             false,
		"duohelm 1.2.0.":              false,
		"":                            false,
		"1.2.0duohelm":                false,
	} {
		err := checkVersionOutput([]byte(out), "1.2.0")
		if (err == nil) != wantOK || (err != nil && !errors.Is(err, ErrVersionMismatch)) {
			t.Errorf("输出 %q：期望通过=%v，实际 %v", out, wantOK, err)
		}
	}
}

func TestMinimalEnvDropsEverythingExceptAllowlist(t *testing.T) {
	t.Setenv("DUOHELM_SECRET_TOKEN", "hunter2")
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid")
	t.Setenv("HOME", "/home/test")
	env := minimalEnv([]string{"EXTRA=1"})
	var gotHome, gotExtra bool
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "DUOHELM_SECRET_TOKEN", "HTTPS_PROXY":
			t.Fatalf("不得把 %s 交给子进程", name)
		case "HOME":
			gotHome = true
		case "EXTRA":
			gotExtra = true
		}
	}
	if !gotHome || !gotExtra || env[len(env)-1] != "EXTRA=1" {
		t.Fatalf("应保留 HOME 并在末尾追加显式项：%v", env)
	}
}

func TestCapBufferKeepsPrefixAndNeverBlocks(t *testing.T) {
	c := &capBuffer{limit: 5}
	for _, s := range []string{"ab", "cdefgh", "ij"} {
		if n, err := c.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write 必须报告全部写入（否则子进程会因管道卡住）：%d %v", n, err)
		}
	}
	if got := c.buf.String(); got != "abcde" {
		t.Fatalf("应只保留前 5 字节，实际 %q", got)
	}
}

func TestSummarizeOutputStripsControlAndKeepsTail(t *testing.T) {
	if got := summarizeOutput([]byte("a\x1b[31mb\x00c\n")); strings.ContainsAny(got, "\x1b\x00") || got != "a[31mbc" {
		t.Fatalf("应去掉控制字符：%q", got)
	}
	long := strings.Repeat("x", 1000) + "TAIL"
	if got := summarizeOutput([]byte(long)); !strings.HasSuffix(got, "TAIL") || len(got) > 400 {
		t.Fatalf("应保留尾部并限长：%d", len(got))
	}
	// 多字节字符：尾部 300 字节的起点落在“错”字中间时不得产生非法 UTF-8。
	cjk := strings.Repeat("错", 200) + "TAIL"
	if got := summarizeOutput([]byte(cjk)); !utf8.ValidString(got) || !strings.HasSuffix(got, "TAIL") {
		t.Fatalf("截断后必须是合法 UTF-8 且保留尾部：%q", got)
	}
	if got := summarizeOutput(nil); got != "（空）" {
		t.Fatalf("%q", got)
	}
}

// 真实子进程：非零退出带输出、超时强杀、只拿到最小环境。
func TestExecRunnerRealProcess(t *testing.T) {
	exe := filepath.Join(t.TempDir(), exeName())
	writeFile(t, exe, helperBytes(t), 0o755)

	out, err := ExecRunner{}.Run(context.Background(), Command{Path: exe, Args: []string{"--version"}, Env: envFor("version:3.4.5")})
	if err != nil || !strings.Contains(string(out), "duohelm 3.4.5") {
		t.Fatalf("成功路径：%q %v", out, err)
	}
	out, err = ExecRunner{}.Run(context.Background(), Command{Path: exe, Env: envFor("crash")})
	if err == nil || !strings.Contains(string(out), "boom") {
		t.Fatalf("非零退出必须返回错误并带输出：%q %v", out, err)
	}
	if _, err := runCmd(context.Background(), ExecRunner{}, 0, Command{Path: exe, Env: envFor("crash")}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("runCmd 应把输出摘要放进错误：%v", err)
	}

	start := time.Now()
	_, err = runCmd(context.Background(), ExecRunner{}, 300*time.Millisecond, Command{Path: exe, Env: envFor("hang")})
	if err == nil || time.Since(start) > 30*time.Second {
		t.Fatalf("超时必须强杀子进程：%v（%v）", err, time.Since(start))
	}

	if _, err := (ExecRunner{}).Run(context.Background(), Command{}); err == nil {
		t.Fatal("空路径应被拒绝")
	}
	if _, err := (ExecRunner{}).Run(context.Background(), Command{Path: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Fatal("不存在的程序应报错")
	}
}

// 子进程看不到更新器自己的环境变量。
func TestExecRunnerDoesNotLeakParentEnv(t *testing.T) {
	t.Setenv("DUOHELM_SECRET_TOKEN", "hunter2")
	exe := filepath.Join(t.TempDir(), exeName())
	writeFile(t, exe, helperBytes(t), 0o755)
	// helperEnv 之外的变量都不会传进去；“env-dump”模式把环境里是否有秘密变量作为输出。
	out, err := ExecRunner{}.Run(context.Background(), Command{Path: exe, Args: []string{"--version"}, Env: envFor("envcheck")})
	if err != nil || string(out) != "clean\n" {
		t.Fatalf("子进程不应看到 DUOHELM_SECRET_TOKEN：%q %v", out, err)
	}
}

package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func helperEnv(mode string) []string { return append(os.Environ(), "P9_TEST_HELPER="+mode) }

func TestRunCmdExitCodeAndOutput(t *testing.T) {
	self, _ := os.Executable()
	r := runCmd(context.Background(), 20*time.Second, helperEnv("exit7"), nil, self)
	if r.Err != nil || r.Code != 7 || r.Stdout != "标准输出" || r.Stderr != "标准错误" {
		t.Fatalf("%+v", r)
	}
}

func TestRunCmdTimeoutKillsChild(t *testing.T) {
	self, _ := os.Executable()
	start := time.Now()
	r := runCmd(context.Background(), 300*time.Millisecond, helperEnv("sleep"), nil, self)
	if r.Err == nil || r.Code != -1 || !strings.Contains(r.Err.Error(), "未结束") {
		t.Fatalf("超时必须是 Err（说明含“未结束”）且 Code=-1，实际 %+v", r)
	}
	if time.Since(start) > 15*time.Second {
		t.Fatalf("超时后没有及时终止子进程：%s", time.Since(start))
	}
}

func TestRunCmdStartFailure(t *testing.T) {
	r := runCmd(context.Background(), time.Second, nil, nil, "/不存在/的/命令")
	if r.Err == nil || r.Code != -1 {
		t.Fatalf("%+v", r)
	}
}

// TestRunCmdNilStdinIsEmpty：stdin 为 nil 时子进程读到 EOF（不是终端、不阻塞）：resume 无 --yes 的“非终端”检查依赖它。
func TestRunCmdNilStdinIsEmpty(t *testing.T) {
	self, _ := os.Executable()
	r := runCmd(context.Background(), 20*time.Second, helperEnv("stdin"), nil, self)
	if r.Err != nil || r.Stdout != "读到 0 字节" {
		t.Fatalf("%+v", r)
	}
	r = runCmd(context.Background(), 20*time.Second, helperEnv("stdin"), strings.NewReader("abc"), self)
	if r.Stdout != "读到 3 字节" {
		t.Fatalf("%+v", r)
	}
}

func TestCliRunnerAppendsDataDir(t *testing.T) {
	self, _ := os.Executable()
	// 被调用的是测试二进制本身：helper 模式在 TestMain 里优先接管（回显收到的参数），不会真的跑测试。
	t.Setenv("P9_TEST_HELPER", "args")
	r := cliRunner(context.Background(), self, "/d", time.Minute)("status", "--json")
	if r.Err != nil || r.Stdout != "status --json --data-dir /d" {
		t.Fatalf("%+v", r)
	}
}

func TestShQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/tmp/p9/duohelm": `'/tmp/p9/duohelm'`,
		"a b":             `'a b'`,
		"it's":            `'it'\''s'`,
		"$(id);`x`":       "'$(id);`x`'",
		"":                `''`,
	} {
		if got := shQuote(in); got != want {
			t.Errorf("shQuote(%q) = %s，期望 %s", in, got, want)
		}
	}
}

func TestHasLine(t *testing.T) {
	scr := "$ echo P9ALIVE_$((6*7))\nP9ALIVE_42  \n  other\n"
	if !hasLine(scr, "P9ALIVE_42") {
		t.Error("整行输出应当匹配（忽略首尾空白）")
	}
	if hasLine("$ echo P9ALIVE_$((6*7))\n", "P9ALIVE_42") {
		t.Error("只有命令回显时不得匹配")
	}
	if hasLine("xP9ALIVE_42\nP9ALIVE_42x\n", "P9ALIVE_42") {
		t.Error("子串不得匹配")
	}
}

func TestHasHighlight(t *testing.T) {
	for _, yes := range []string{
		"\x1b[1;38;5;231;48;5;196m HALTED \x1b[0m",
		"\x1b[48;5;196mx",
		"\x1b[41mx",
		"\x1b[1;97;101mx",
		"\x1b[48;2;255;0;0mx",
	} {
		if !hasHighlight(yes) {
			t.Errorf("应识别为红底：%q", yes)
		}
	}
	for _, no := range []string{"HALTED 已急停", "\x1b[48;5;238mx", "\x1b[38;5;196mx（前景红）", "\x1b[141mx", "\x1b[1;4mx"} {
		if hasHighlight(no) {
			t.Errorf("不应识别为红底：%q", no)
		}
	}
}

func TestMedianAndTail(t *testing.T) {
	ds := []time.Duration{5, 1, 9, 3, 7}
	if m := median(ds); m != 5 {
		t.Errorf("median = %v", m)
	}
	if ds[0] != 5 {
		t.Error("median 不得改动入参的顺序")
	}
	if m := median([]time.Duration{4, 2}); m != 4 {
		t.Errorf("偶数个取靠后的：%v", m)
	}
	if got := tail("  abc  ", 10); got != "abc" {
		t.Errorf("tail = %q", got)
	}
	got := tail("前缀"+strings.Repeat("好", 10), 7) // 7 字节从多字节字符中间截断
	if !strings.HasPrefix(got, "…") || strings.ContainsRune(got, '�') {
		t.Errorf("截断后不得含残缺字符：%q", got)
	}
}

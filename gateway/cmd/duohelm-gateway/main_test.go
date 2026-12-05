package main

import (
	"bytes"
	"testing"
)

func TestRunVersion(t *testing.T) {
	var stdout bytes.Buffer
	if err := run([]string{"--version"}, &stdout); err != nil {
		t.Fatalf("run(--version) 返回错误: %v", err)
	}
	if got, want := stdout.String(), "duohelm-gateway dev\n"; got != want {
		t.Errorf("run(--version) 输出 = %q, 期望 %q", got, want)
	}
}

// 无参数、未知参数与多余参数都必须报错且不向 stdout 输出，
// 避免调用方把一条错误当成版本信息解析。
func TestRunRejectsUnsupportedArgs(t *testing.T) {
	cases := map[string][]string{
		"无参数":    nil,
		"未知参数":   {"--bogus"},
		"版本后多参数": {"--version", "extra"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout bytes.Buffer
			if err := run(args, &stdout); err == nil {
				t.Errorf("run(%q) 期望返回错误, 实际为 nil", args)
			}
			if stdout.Len() != 0 {
				t.Errorf("run(%q) 出错时 stdout 应为空, 实际 %q", args, stdout.String())
			}
		})
	}
}

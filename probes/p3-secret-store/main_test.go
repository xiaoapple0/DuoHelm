package main

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestMain：测试二进制自己重入扮演子进程（P3_ROLE=child，使用内存假候选）与“睡眠者”（P3_ROLE=sleeper，给采样器当观察对象）。
// 测试里不启动 go 子进程，也绝不触碰真实密钥库：所有候选都是内存假实现。
func TestMain(m *testing.M) {
	switch os.Getenv(envRole) {
	case "child":
		registerTestCandidates()
		os.Exit(runChild())
	case "sleeper":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// registerTestCandidates 注册测试用假候选；findCandidate 会在真实候选之外查找它们。
func registerTestCandidates() {
	testCandidates = []Candidate{
		{ID: "fake-good", Title: "内存假实现（正常）", Open: func(context.Context) (Store, string, error) { return newFakeStore(), "fake", nil }},
		{ID: "fake-unsupported", Title: "内存假实现（不支持）", Open: func(context.Context) (Store, string, error) {
			return nil, "", &UnsupportedError{Reason: "测试：本平台不支持"}
		}},
		{ID: "fake-limit", Title: "内存假实现（2560 字节上限）", Open: func(context.Context) (Store, string, error) {
			f := newFakeStore()
			f.maxLen = 2560
			return f, "fake", nil
		}},
	}
}

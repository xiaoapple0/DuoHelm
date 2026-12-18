package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRealMainUsageErrors(t *testing.T) {
	for name, args := range map[string][]string{
		"未知参数":    {"-nope"},
		"多余位置参数":  {"extra"},
		"负延迟":     {"-latency", "-1s"},
		"过大延迟":    {"-latency", "1h"},
		"不存在的二进制": {"-duohelm", filepath.Join(t.TempDir(), "missing")},
		"没有 venv": {"-plugin-dir", t.TempDir()},
	} {
		var out, errb bytes.Buffer
		if code := realMain(args, &out, &errb); code != exitUsage {
			t.Errorf("%s: 退出码 %d，期望 %d（stderr=%s）", name, code, exitUsage, errb.String())
		}
		if strings.Contains(out.String(), "总判定") {
			t.Errorf("%s: 参数错误时不应输出判定", name)
		}
	}
}

func TestRealMainVenvHintMentionsUvSync(t *testing.T) {
	var out, errb bytes.Buffer
	if code := realMain([]string{"-plugin-dir", t.TempDir()}, &out, &errb); code != exitUsage || !strings.Contains(errb.String(), "uv sync --frozen") {
		t.Fatalf("code=%d stderr=%s", code, errb.String())
	}
}

func TestModuleRootFindsRoot(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module github.com/xiaoapple0/duohelm\n\ngo 1.26\n")
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := moduleRoot(sub); err != nil || got != root {
		t.Fatalf("got=%q err=%v", got, err)
	}
	// 只有探针自己的 go.mod（模块路径不同）不算根模块。
	other := t.TempDir()
	writeFile(t, filepath.Join(other, "go.mod"), "module github.com/xiaoapple0/duohelm/probes/p6-gateway-sim\n")
	if _, err := moduleRoot(other); err == nil {
		t.Fatal("探针模块不是根模块")
	}
}

// TestEndToEnd 用真实二进制跑完整的七个场景（约一分钟）。需要 P6_E2E=1，并且 plugins/sim-echo 已 uv sync --frozen；
// 默认不跑：工作流直接运行探针本身，这里只让开发者在本机一键复现。
func TestEndToEnd(t *testing.T) {
	if os.Getenv("P6_E2E") != "1" {
		t.Skip("设置 P6_E2E=1 才运行真实二进制的端到端用例")
	}
	var out, errb bytes.Buffer
	work := filepath.Join(t.TempDir(), "w")
	code := realMain([]string{"-work-dir", work, "-latency", (50 * time.Millisecond).String()}, &out, &errb)
	t.Log(out.String())
	if code != exitOK {
		t.Fatalf("退出码 %d\n%s", code, errb.String())
	}
}

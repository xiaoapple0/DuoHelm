package main

import (
	"bytes"
	"os"
	"testing"
)

// TestRealBinary 对真实 duohelm 二进制跑完整探针（离线、沙箱）。由环境变量 P10_DUOHELM_BIN 指向二进制；未设置时跳过，
// 所以默认 `go test ./...` 不依赖构建产物。run 在任何 FAIL 时返回非零，所以退出码 0 即“没有 FAIL”。
func TestRealBinary(t *testing.T) {
	bin := os.Getenv("P10_DUOHELM_BIN")
	if bin == "" {
		t.Skip("未设置 P10_DUOHELM_BIN（指向 duohelm 二进制）；跳过真实二进制端到端运行")
	}
	var out, errb bytes.Buffer
	code := run([]string{"-duohelm", bin, "-work-dir", t.TempDir()}, &out, &errb)
	t.Log("\n" + out.String())
	if code != 0 {
		t.Fatalf("探针退出码 %d：%s", code, errb.String())
	}
}

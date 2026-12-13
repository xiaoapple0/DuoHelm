package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 非 *os.File 与普通文件都不是终端：resume 在这些输入下没有 --yes 必须被拒绝（Fail-Closed）。
func TestIsTerminalRejectsNonTerminals(t *testing.T) {
	if isTerminal(strings.NewReader("resume\n")) {
		t.Error("strings.Reader 不是终端")
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "in"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if isTerminal(f) {
		t.Error("普通文件不是终端")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	if isTerminal(r) {
		t.Error("管道不是终端")
	}
}

package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

const (
	fpA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fpB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// newStore 在沙箱里的一个新数据目录上打开 Store。
func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "gw-data")
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, dir
}

// writeRaw 用 0600 写入一个状态文件（模拟磁盘上已有的内容，含损坏内容）。
func writeRaw(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readRaw(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// noTempFiles 断言目录里没有遗留的 .tmp- 临时文件。
func noTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("遗留临时文件 %s", e.Name())
		}
	}
}

// blockWrites 把目标文件名占成一个目录：之后对该文件的原子重命名在三个平台上都会失败，用来构造“落盘失败”。
func blockWrites(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
		t.Fatal(err)
	}
}

func removePeersFile(t *testing.T, dir string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, peersFile)); err != nil {
		t.Fatal(err)
	}
}

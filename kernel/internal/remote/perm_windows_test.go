//go:build windows

package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/xiaoapple0/duohelm/internal/winacl"
	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

// assertPrivateTree 断言目录与其中每个文件的实际生效 DACL 都只允许本人、SYSTEM 与 Administrators。
func assertPrivateTree(t *testing.T, dir string) {
	t.Helper()
	if err := winacl.CheckPrivateDir(dir); err != nil {
		t.Errorf("目录 DACL: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatalf("%s 里没有文件，断言本身失效", dir)
	}
	for _, en := range entries {
		f, err := os.Open(filepath.Join(dir, en.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := winacl.CheckPrivateHandle(windows.Handle(f.Fd())); err != nil {
			t.Errorf("%s 的 DACL: %v", en.Name(), err)
		}
		_ = f.Close()
	}
}

func widenDir(t *testing.T, dir string) { t.Helper(); winacltest.GrantUsers(t, dir) }

// makeWideDir 新建一个继承 %TEMP% 的目录并额外授予 Users，保证它一定“过宽”。
func makeWideDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	widenDir(t, dir)
}

// widenFile 给文件追加 Everyone（S-1-1-0）的读取允许 ACE。
func widenFile(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("icacls", path, "/grant", "*S-1-1-0:(R)").CombinedOutput(); err != nil {
		t.Fatalf("追加 Everyone ACE 到 %s: %v\n%s", path, err, out)
	}
}

//go:build windows

package pluginipc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

// Go 1.23+ 的 Windows 上 Lstat 对目录联接不置 ModeSymlink 而是置 ModeIrregular：
// 私有目录检查必须把它当作不安全的目录拒绝（符号链接之外的另一类重解析点）。
func TestVerifyPrivateDirRejectsJunction(t *testing.T) {
	sb := testsandbox.New(t)
	target := filepath.Join(sb.Root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(sb.Root, "link")
	winacltest.MakeJunction(t, link, target)
	if err := verifyPrivateDir(link, currentUID()); !errors.Is(err, ErrUnsafeDir) {
		t.Fatalf("目录联接应以 ErrUnsafeDir 被拒绝: %v", err)
	}
	if err := verifyPrivateDir(target, currentUID()); err != nil {
		t.Fatalf("普通目录不受影响: %v", err)
	}
}

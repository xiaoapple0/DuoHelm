package apistate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestDefaultDataDirIsUserConfigDirDuohelm(t *testing.T) {
	sb := testsandbox.New(t)
	got, err := DefaultDataDir()
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(base, "duohelm"); got != want {
		t.Errorf("DefaultDataDir() = %q，期望 %q", got, want)
	}
	if !strings.HasPrefix(got, sb.Root) {
		t.Errorf("沙箱下默认数据目录应在沙箱内: %q（沙箱 %q）", got, sb.Root)
	}
}

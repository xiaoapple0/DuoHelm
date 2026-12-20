package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathWithinSegmentBoundary(t *testing.T) {
	root := t.TempDir()
	py := filepath.Join(root, "python")
	other := filepath.Join(root, "python-other")
	for _, d := range []string{py, filepath.Join(py, "lib"), other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		child string
		want  bool
	}{
		{py, true},
		{filepath.Join(py, "lib"), true},
		{filepath.Join(py, "不存在", "x"), true}, // 目标不存在时退回 Clean，仍按分段判定
		{other, false},                        // 字符串前缀相同但不是子目录
		{root, false},
		{filepath.Join(py, "..", "python-other"), false},
		{"", false},
	}
	for _, c := range cases {
		if got := pathWithin(py, c.child); got != c.want {
			t.Errorf("pathWithin(%q, %q) = %v，期望 %v", py, c.child, got, c.want)
		}
	}
}

// macOS 的 /var、/tmp 是符号链接，Python 的 sys.base_prefix 会报告解析后的真实路径；
// 这里用符号链接复现“一侧经链接、一侧已解析”，无法创建符号链接的环境带原因跳过。
func TestPathWithinResolvesSymlinks(t *testing.T) {
	real := t.TempDir()
	py := filepath.Join(real, "python")
	if err := os.MkdirAll(filepath.Join(py, "lib"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("无法创建符号链接（Windows 需要特权；目录联接不被 EvalSymlinks 解析，不能替代）：%v", err)
	}
	viaLink := filepath.Join(link, "python")
	if !pathWithin(viaLink, filepath.Join(py, "lib")) {
		t.Errorf("base 经符号链接、child 已解析：应判为在目录内")
	}
	if !pathWithin(py, filepath.Join(viaLink, "lib")) {
		t.Errorf("base 已解析、child 经符号链接：应判为在目录内")
	}
	if pathWithin(viaLink, filepath.Join(real, "python-other")) {
		t.Errorf("符号链接解析后仍须按分段判定")
	}
}

// 用确定性的假 eval 复现 macOS：/var 是指向 /private/var 的符号链接，只有已存在的路径能被解析，
// 不存在的路径 eval 返回错误。不依赖宿主的符号链接权限，三个平台行为一致。
func TestResolveWithNonexistentUnderSymlink(t *testing.T) {
	fs := func(p string) string { return filepath.FromSlash(p) }
	existing := map[string]string{
		fs("/var"):          fs("/private/var"),
		fs("/var/f"):        fs("/private/var/f"),
		fs("/var/f/py"):     fs("/private/var/f/py"),
		fs("/var/f/py/lib"): fs("/private/var/f/py/lib"),
	}
	eval := func(p string) (string, error) {
		if r, ok := existing[p]; ok {
			return r, nil
		}
		return "", os.ErrNotExist
	}
	cases := map[string]string{
		fs("/var/f/py"):       fs("/private/var/f/py"),
		fs("/var/f/py/不存在/x"): fs("/private/var/f/py/不存在/x"),
		fs("/var/f/其他/y"):     fs("/private/var/f/其他/y"),
		fs("/nowhere/a"):      fs("/nowhere/a"),
	}
	for in, want := range cases {
		if got := resolveWith(in, eval); got != want {
			t.Errorf("resolveWith(%q) = %q，期望 %q", in, got, want)
		}
	}
	// 同一棵树下已存在与不存在的路径，规整后必须仍能判定归属。
	py, ghost := resolveWith(fs("/var/f/py"), eval), resolveWith(fs("/var/f/py/不存在/x"), eval)
	if rel, err := filepath.Rel(py, ghost); err != nil || rel != filepath.Join("不存在", "x") {
		t.Errorf("Rel(%q, %q) = %q, %v", py, ghost, rel, err)
	}
}

package main

import (
	"archive/tar"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestForbiddenPath(t *testing.T) {
	bad := []string{
		"probes/p1/x", "pkg/probes/x", "pkg/PROBES/x", "pkg/Probes./x", "pkg/probes /x", `pkg\probes\x`, "probes",
		"pkg/check71", "pkg/check72.exe", "pkg/CHECK74.EXE", "pkg/mock-daemon", "pkg/duohelm-sign", "pkg/duohelm-sign.exe",
		"pkg/p7-desktop-shell/x", "pkg/p8-packaging-update", "pkg/p9-cli-tui/main.go",
	}
	for _, n := range bad {
		if forbiddenPath(n) == "" {
			t.Errorf("%q 应被判违规", n)
		}
	}
	good := []string{
		"pkg/duohelm", "pkg/duohelm.exe", "pkg/uv.exe", "pkg/plugins/sim-echo/duohelm.toml", "pkg/wheels/grpcio-1.86.0.whl",
		"pkg/python/lib/probe_helper.py", "pkg/myprobes/x", "pkg/probes2/x", "pkg/duohelm-signature.txt",
	}
	for _, n := range good {
		if why := forbiddenPath(n); why != "" {
			t.Errorf("%q 不应违规：%s", n, why)
		}
	}
}

func TestScanNamesCountsAndFlags(t *testing.T) {
	v, n := scanNames([]string{"a/duohelm", "a/probes/x", "a/uv"})
	if n != 3 || len(v) != 1 || !strings.Contains(v[0], "a/probes/x") {
		t.Fatalf("v=%v n=%d", v, n)
	}
	if _, n := scanNames(nil); n != 0 {
		t.Fatalf("空输入应扫描 0 条，实际 %d", n)
	}
}

func TestArchiveNamesBothFormats(t *testing.T) {
	dir := t.TempDir()
	files := []fileSpec{{Name: "pkg/duohelm", Body: "x"}, {Name: "pkg/probes/p8/x", Body: "x"}}
	for _, p := range []string{writeTarGz(t, dir, "a.tar.gz", files), writeZip(t, dir, "a.zip", files)} {
		names, err := archiveNames(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		v, n := scanNames(names)
		if n != 2 || len(v) != 1 {
			t.Errorf("%s: names=%v v=%v", filepath.Base(p), names, v)
		}
	}
	if _, err := archiveNames(filepath.Join(dir, "a.rar")); err == nil {
		t.Error("不支持的格式应报错")
	}
	bad := filepath.Join(dir, "broken.tar.gz")
	if err := os.WriteFile(bad, []byte("not gzip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := archiveNames(bad); err == nil {
		t.Error("损坏的压缩包应报错而不是返回空列表")
	}
}

func TestScanTree(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "Probes", "p"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "Probes", "p", "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ok"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	v, n, err := scanTree(root)
	if err != nil || n != 5 || len(v) < 1 {
		t.Fatalf("v=%v n=%d err=%v", v, n, err)
	}
	empty := t.TempDir()
	if v, n, err := scanTree(empty); err != nil || n != 0 || len(v) != 0 {
		t.Fatalf("空目录：v=%v n=%d err=%v", v, n, err)
	}
}

func TestExtractArchiveOK(t *testing.T) {
	dir := t.TempDir()
	files := []fileSpec{
		{Name: "pkg/", Type: tar.TypeDir, Mode: 0o755},
		{Name: "pkg/duohelm", Body: "bin", Mode: 0o755},
		{Name: "pkg/plugins/sim-echo/duohelm.toml", Body: "t"},
	}
	for _, src := range []string{writeTarGz(t, dir, "a.tar.gz", files), writeZip(t, dir, "a.zip", files[1:])} {
		dst := filepath.Join(dir, "out-"+filepath.Base(src))
		top, err := extractArchive(src, dst)
		if err != nil || top != "pkg" {
			t.Fatalf("%s: top=%q err=%v", src, top, err)
		}
		b, err := os.ReadFile(filepath.Join(dst, "pkg", "plugins", "sim-echo", "duohelm.toml"))
		if err != nil || string(b) != "t" {
			t.Errorf("内容不对：%q %v", b, err)
		}
		if runtime.GOOS != "windows" {
			st, err := os.Stat(filepath.Join(dst, "pkg", "duohelm"))
			if err != nil || st.Mode().Perm() != 0o755 {
				t.Errorf("可执行位丢失：%v %v", st, err)
			}
			st, _ = os.Stat(filepath.Join(dst, "pkg", "plugins", "sim-echo", "duohelm.toml"))
			if st.Mode().Perm() != 0o644 {
				t.Errorf("普通文件权限应为 0644：%v", st.Mode())
			}
		}
	}
}

func TestExtractArchiveRejects(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name  string
		files []fileSpec
		want  string
	}{
		{"zip-slip", []fileSpec{{Name: "pkg/../../evil", Body: "x"}}, "越出"},
		{"abs", []fileSpec{{Name: "/etc/evil", Body: "x"}}, "不合法"},
		{"backslash", []fileSpec{{Name: `pkg\evil`, Body: "x"}}, "不合法"},
		{"drive", []fileSpec{{Name: `C:evil`, Body: "x"}}, "不合法"},
		{"two-tops", []fileSpec{{Name: "a/x", Body: "x"}, {Name: "b/x", Body: "x"}}, "顶层目录"},
		{"top-is-file", []fileSpec{{Name: "onlyfile", Body: "x"}}, "不是目录"},
		{"symlink", []fileSpec{{Name: "pkg/l", Type: tar.TypeSymlink, Link: "/etc/passwd"}}, "不允许"},
		{"hardlink", []fileSpec{{Name: "pkg/l", Type: tar.TypeLink, Link: "pkg/x"}}, "不允许"},
	}
	for _, c := range cases {
		src := writeTarGz(t, dir, c.name+".tar.gz", c.files)
		_, err := extractArchive(src, filepath.Join(dir, "out-"+c.name))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err=%v，期望含 %q", c.name, err, c.want)
		}
	}
	// zip 里的符号链接（unix 模式位）同样拒绝。
	src := writeZip(t, dir, "sym.zip", []fileSpec{{Name: "pkg/l", Type: tar.TypeSymlink, Body: "/etc/passwd"}})
	if _, err := extractArchive(src, filepath.Join(dir, "out-sym")); err == nil {
		t.Error("zip 符号链接应被拒绝")
	}
	// 逃逸目标没有被写出。
	if _, err := os.Stat(filepath.Join(dir, "evil")); err == nil {
		t.Error("Zip Slip 写出了目标目录之外的文件")
	}
	if _, err := extractArchive(filepath.Join(dir, "a.rar"), filepath.Join(dir, "o")); err == nil {
		t.Error("不支持的格式应报错")
	}
}

func TestScannerSelfCheckPasses(t *testing.T) {
	p := &probe{cfg: config{WorkDir: t.TempDir()}}
	if msg := p.scannerSelfCheck(); msg != "" {
		t.Fatalf("自检应通过：%s", msg)
	}
}

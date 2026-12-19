package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 本文件的所有压缩包都在内存里构造，不依赖外部 tar / zip 工具；符号链接条目只存在于归档字节里，
// 不在磁盘上创建链接，所以 Windows 上也能跑（被测代码正是要保证“绝不会把链接解出来”）。

type tarEnt struct {
	name string
	typ  byte // 0 表示普通文件
	body string
	link string
	mode int64 // 0 表示 0644
}

func buildTarGz(t testing.TB, ents []tarEnt) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range ents {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: mode, Linkname: e.link}
		if typ == tar.TypeXGlobalHeader { // 标准库要求全局头只带 PAXRecords
			h = &tar.Header{Typeflag: typ, PAXRecords: map[string]string{"comment": "global"}}
		}
		if typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("写 tar 头 %q: %v", e.name, err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type zipEnt struct {
	name string
	body string
	mode fs.FileMode // 0 表示 0644 普通文件
}

func buildZip(t testing.TB, ents []zipEnt) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range ents {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatalf("写 zip 头 %q: %v", e.name, err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

var roomy = Limits{MaxFiles: 100, MaxFileSize: 1 << 20, MaxTotalSize: 4 << 20}

// extraction 是一次解压的现场：parent 是私有父目录，dest = parent/out。
type extraction struct {
	parent, dest string
}

func newExtraction(t testing.TB) extraction {
	t.Helper()
	p := t.TempDir()
	return extraction{parent: p, dest: filepath.Join(p, "out")}
}

func (x extraction) tarGz(t testing.TB, data []byte, lim Limits) error {
	t.Helper()
	return ExtractTarGz(bytes.NewReader(data), x.dest, lim)
}

func (x extraction) zip(t testing.TB, data []byte, lim Limits) error {
	t.Helper()
	return ExtractZip(bytes.NewReader(data), int64(len(data)), x.dest, lim)
}

// requireRejectedAndClean 要求解压失败且错误匹配 want，并且现场干净：dest 已被清理，parent 里没有任何东西
// （也就是没有任何文件逃出 dest）。
func (x extraction) requireRejectedAndClean(t testing.TB, err, want error) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望拒绝（%v），实际解压成功；现场：%v", want, listDir(t, x.parent))
	}
	if !errors.Is(err, want) {
		t.Fatalf("期望错误匹配 %v，实际 %v", want, err)
	}
	if left := listDir(t, x.parent); len(left) != 0 {
		t.Fatalf("拒绝后现场必须干净，实际残留 %v", left)
	}
}

func listDir(t testing.TB, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// readTree 返回 dest 下的文件（相对路径 → 内容），目录以 "dir/" 结尾、内容为空。
func readTree(t testing.TB, dest string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dest {
			return nil
		}
		rel, _ := filepath.Rel(dest, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			got[rel+"/"] = ""
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		got[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestExtractGoodArchivesBothFormats(t *testing.T) {
	want := map[string]string{
		"bin/":                "",
		"bin/duohelm":         "BIN",
		"plugins/":            "",
		"plugins/sim-echo/":   "",
		"plugins/sim-echo/x":  "X",
		"README.md":           "readme",
		"empty-dir/":          "",
		"plugins/sim-echo/y/": "",
	}
	tarData := buildTarGz(t, []tarEnt{
		{name: "./", typ: tar.TypeDir, mode: 0o755},
		{name: "./bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "./bin/duohelm", body: "BIN", mode: 0o755},
		{name: "plugins/sim-echo/x", body: "X"}, // 父目录隐式创建
		{name: "plugins/", typ: tar.TypeDir},    // 目录条目晚于其下文件出现
		{name: "plugins/", typ: tar.TypeDir},    // 目录条目可以重复
		{name: "README.md", body: "readme"},
		{name: "empty-dir/", typ: tar.TypeDir},
		{name: "plugins/sim-echo/y/", typ: tar.TypeDir},
	})
	zipData := buildZip(t, []zipEnt{
		{name: "bin/", mode: fs.ModeDir | 0o755},
		{name: "bin/duohelm", body: "BIN", mode: 0o755},
		{name: "plugins/sim-echo/x", body: "X"},
		{name: "plugins/", mode: fs.ModeDir | 0o755},
		{name: "README.md", body: "readme"},
		{name: "empty-dir/", mode: fs.ModeDir | 0o755},
		{name: "plugins/sim-echo/y/", mode: fs.ModeDir | 0o755},
	})
	for _, c := range []struct {
		name string
		run  func(extraction) error
	}{
		{"tar.gz", func(x extraction) error { return x.tarGz(t, tarData, roomy) }},
		{"zip", func(x extraction) error { return x.zip(t, zipData, roomy) }},
	} {
		x := newExtraction(t)
		if err := c.run(x); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := readTree(t, x.dest)
		if len(got) != len(want) {
			t.Errorf("%s: 解出 %v，期望 %v", c.name, got, want)
		}
		for k, v := range want {
			if g, ok := got[k]; !ok || g != v {
				t.Errorf("%s: %q = %q（存在=%v），期望 %q", c.name, k, g, ok, v)
			}
		}
		if runtime.GOOS != "windows" {
			assertPerm(t, filepath.Join(x.dest, "bin", "duohelm"), 0o755)
			assertPerm(t, filepath.Join(x.dest, "README.md"), 0o644)
		}
	}
}

func assertPerm(t testing.TB, path string, want fs.FileMode) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != want {
		t.Errorf("%s 权限 %v，期望 %v", path, st.Mode().Perm(), want)
	}
}

func TestExtractNormalizesModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不保留 POSIX 权限位")
	}
	// setuid / setgid / sticky 与宽松的组、其他位都不得带出；含任一可执行位的归一为 0755。
	x := newExtraction(t)
	data := buildTarGz(t, []tarEnt{
		{name: "suid", body: "x", mode: 0o4777},
		{name: "ro", body: "x", mode: 0o400},
		{name: "ex", body: "x", mode: 0o100},
		{name: "wide", body: "x", mode: 0o666},
	})
	if err := x.tarGz(t, data, roomy); err != nil {
		t.Fatal(err)
	}
	assertPerm(t, filepath.Join(x.dest, "suid"), 0o755)
	assertPerm(t, filepath.Join(x.dest, "ro"), 0o644)
	assertPerm(t, filepath.Join(x.dest, "ex"), 0o755)
	assertPerm(t, filepath.Join(x.dest, "wide"), 0o644)
}

// 条目名的恶意写法：两种格式都必须拒绝，且不得有任何文件逃出 dest（parent 必须保持为空）。
var badNames = []struct{ why, name string }{
	{"相对穿越", "../evil.txt"},
	{"深处穿越", "a/b/../../../evil.txt"},
	{"仅 .. 段", ".."},
	{"目录里的 ..", "ok/../../evil.txt"},
	{"绝对路径", "/etc/evil.txt"},
	{"UNC 路径", "//host/share/evil.txt"},
	{"Windows 盘符", "C:/evil.txt"},
	{"盘符相对", "C:evil.txt"},
	{"反斜杠穿越", `..\evil.txt`},
	{"反斜杠分隔", `a\b.txt`},
	{"反斜杠绝对", `\evil.txt`},
	{"中间的 . 段", "a/./b.txt"},
	{"空路径段", "a//b.txt"},
	{"NTFS 备用数据流", "a.txt:stream"},
	{"控制字符", "a\x01b.txt"},
	{"保留设备名", "dir/NUL"},
	{"带扩展名的保留设备名", "con.txt"},
	{"路径段以点结尾", "dir./x"},
	{"路径段以空格结尾", "dir /x"},
	{"通配符", "a*.txt"},
	{"超长路径", strings.Repeat("a/", 600) + "x"},
	{"超长路径段", strings.Repeat("a", 300)},
	{"嵌套过深", strings.Repeat("d/", 70) + "x"},
}

func TestExtractRejectsZipSlipNames(t *testing.T) {
	for _, c := range badNames {
		t.Run("tar/"+c.why, func(t *testing.T) {
			x := newExtraction(t)
			data := buildTarGz(t, []tarEnt{{name: "good.txt", body: "ok"}, {name: c.name, body: "pwn"}})
			x.requireRejectedAndClean(t, x.tarGz(t, data, roomy), ErrUnsafeArchive)
		})
		t.Run("zip/"+c.why, func(t *testing.T) {
			x := newExtraction(t)
			data := buildZip(t, []zipEnt{{name: "good.txt", body: "ok"}, {name: c.name, body: "pwn"}})
			x.requireRejectedAndClean(t, x.zip(t, data, roomy), ErrUnsafeArchive)
		})
	}
}

func TestExtractRejectsBadDirectoryNames(t *testing.T) {
	// 目录条目走同一套校验，不能因为“只是目录”而放过穿越。
	x := newExtraction(t)
	data := buildTarGz(t, []tarEnt{{name: "../outdir/", typ: tar.TypeDir}})
	x.requireRejectedAndClean(t, x.tarGz(t, data, roomy), ErrUnsafeArchive)

	x = newExtraction(t)
	zdata := buildZip(t, []zipEnt{{name: "../outdir/", mode: fs.ModeDir | 0o755}})
	x.requireRejectedAndClean(t, x.zip(t, zdata, roomy), ErrUnsafeArchive)
}

func TestExtractRejectsLinksAndSpecialFiles(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	special := []struct {
		why string
		ent tarEnt
	}{
		{"符号链接（相对）", tarEnt{name: "link", typ: tar.TypeSymlink, link: "../outside"}},
		{"符号链接（绝对）", tarEnt{name: "link", typ: tar.TypeSymlink, link: outside}},
		{"符号链接指向自身目录", tarEnt{name: "link", typ: tar.TypeSymlink, link: "."}},
		{"硬链接", tarEnt{name: "hard", typ: tar.TypeLink, link: "good.txt"}},
		{"硬链接指向目录外", tarEnt{name: "hard", typ: tar.TypeLink, link: "../outside/keep.txt"}},
		{"字符设备", tarEnt{name: "dev", typ: tar.TypeChar}},
		{"块设备", tarEnt{name: "dev", typ: tar.TypeBlock}},
		{"FIFO", tarEnt{name: "fifo", typ: tar.TypeFifo}},
		{"PAX 全局头", tarEnt{name: "g", typ: tar.TypeXGlobalHeader}},
	}
	for _, c := range special {
		t.Run(c.why, func(t *testing.T) {
			x := newExtraction(t)
			data := buildTarGz(t, []tarEnt{{name: "good.txt", body: "ok"}, c.ent})
			x.requireRejectedAndClean(t, x.tarGz(t, data, roomy), ErrUnsafeArchive)
		})
	}

	// 经典的符号链接逃逸：先放指向目录外的链接，再写“经链接”的文件。必须在链接条目就被拒绝，目录外一个字节都不能多。
	t.Run("符号链接逃逸链", func(t *testing.T) {
		x := newExtraction(t)
		data := buildTarGz(t, []tarEnt{
			{name: "link", typ: tar.TypeSymlink, link: outside},
			{name: "link/pwn.txt", body: "pwn"},
		})
		x.requireRejectedAndClean(t, x.tarGz(t, data, roomy), ErrUnsafeArchive)
		if got := listDir(t, outside); len(got) != 1 || got[0] != "keep.txt" {
			t.Fatalf("链接目标目录被改动: %v", got)
		}
	})
	t.Run("zip 符号链接逃逸链", func(t *testing.T) {
		x := newExtraction(t)
		data := buildZip(t, []zipEnt{
			{name: "link", body: outside, mode: fs.ModeSymlink | 0o777},
			{name: "link/pwn.txt", body: "pwn"},
		})
		x.requireRejectedAndClean(t, x.zip(t, data, roomy), ErrUnsafeArchive)
		if got := listDir(t, outside); len(got) != 1 || got[0] != "keep.txt" {
			t.Fatalf("链接目标目录被改动: %v", got)
		}
	})
	t.Run("zip 单独的符号链接与特殊文件", func(t *testing.T) {
		for _, m := range []fs.FileMode{fs.ModeSymlink, fs.ModeNamedPipe, fs.ModeDevice, fs.ModeDevice | fs.ModeCharDevice, fs.ModeSocket} {
			x := newExtraction(t)
			data := buildZip(t, []zipEnt{{name: "special", body: "", mode: m | 0o644}})
			x.requireRejectedAndClean(t, x.zip(t, data, roomy), ErrUnsafeArchive)
		}
	})
}

func TestExtractRejectsCollisions(t *testing.T) {
	cases := []struct {
		why  string
		tarE []tarEnt
		zipE []zipEnt
	}{
		{"重复文件",
			[]tarEnt{{name: "a.txt", body: "1"}, {name: "a.txt", body: "2"}},
			[]zipEnt{{name: "a.txt", body: "1"}, {name: "a.txt", body: "2"}}},
		{"仅大小写不同的文件",
			[]tarEnt{{name: "a.txt", body: "1"}, {name: "A.txt", body: "2"}},
			[]zipEnt{{name: "a.txt", body: "1"}, {name: "A.txt", body: "2"}}},
		{"仅大小写不同的目录",
			[]tarEnt{{name: "d/x", body: "1"}, {name: "D/y", body: "2"}},
			[]zipEnt{{name: "d/x", body: "1"}, {name: "D/y", body: "2"}}},
		{"文件后同名目录",
			[]tarEnt{{name: "d", body: "1"}, {name: "d/", typ: tar.TypeDir}},
			[]zipEnt{{name: "d", body: "1"}, {name: "d/", mode: fs.ModeDir | 0o755}}},
		{"目录后同名文件",
			[]tarEnt{{name: "d/", typ: tar.TypeDir}, {name: "d", body: "1"}},
			[]zipEnt{{name: "d/", mode: fs.ModeDir | 0o755}, {name: "d", body: "1"}}},
		{"文件充当父目录",
			[]tarEnt{{name: "d", body: "1"}, {name: "d/x", body: "2"}},
			[]zipEnt{{name: "d", body: "1"}, {name: "d/x", body: "2"}}},
	}
	for _, c := range cases {
		t.Run("tar/"+c.why, func(t *testing.T) {
			x := newExtraction(t)
			x.requireRejectedAndClean(t, x.tarGz(t, buildTarGz(t, c.tarE), roomy), ErrUnsafeArchive)
		})
		t.Run("zip/"+c.why, func(t *testing.T) {
			x := newExtraction(t)
			x.requireRejectedAndClean(t, x.zip(t, buildZip(t, c.zipE), roomy), ErrUnsafeArchive)
		})
	}
}

func TestExtractEnforcesSizeLimits(t *testing.T) {
	lim := Limits{MaxFiles: 5, MaxFileSize: 100, MaxTotalSize: 250}
	big := strings.Repeat("A", 101)
	ok100 := strings.Repeat("A", 100)

	t.Run("单文件超限一字节", func(t *testing.T) {
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.tarGz(t, buildTarGz(t, []tarEnt{{name: "f", body: big}}), lim), ErrArchiveTooLarge)
		x = newExtraction(t)
		x.requireRejectedAndClean(t, x.zip(t, buildZip(t, []zipEnt{{name: "f", body: big}}), lim), ErrArchiveTooLarge)
	})
	t.Run("恰在单文件与总量上限是允许的", func(t *testing.T) {
		x := newExtraction(t)
		data := buildTarGz(t, []tarEnt{{name: "a", body: ok100}, {name: "b", body: ok100}, {name: "c", body: strings.Repeat("A", 50)}})
		if err := x.tarGz(t, data, lim); err != nil {
			t.Fatalf("恰好 250 字节的总量应通过: %v", err)
		}
		x = newExtraction(t)
		zdata := buildZip(t, []zipEnt{{name: "a", body: ok100}, {name: "b", body: ok100}, {name: "c", body: strings.Repeat("A", 50)}})
		if err := x.zip(t, zdata, lim); err != nil {
			t.Fatalf("zip 恰好 250 字节的总量应通过: %v", err)
		}
	})
	t.Run("总量超限一字节", func(t *testing.T) {
		x := newExtraction(t)
		data := buildTarGz(t, []tarEnt{{name: "a", body: ok100}, {name: "b", body: ok100}, {name: "c", body: strings.Repeat("A", 51)}})
		x.requireRejectedAndClean(t, x.tarGz(t, data, lim), ErrArchiveTooLarge)
		x = newExtraction(t)
		zdata := buildZip(t, []zipEnt{{name: "a", body: ok100}, {name: "b", body: ok100}, {name: "c", body: strings.Repeat("A", 51)}})
		x.requireRejectedAndClean(t, x.zip(t, zdata, lim), ErrArchiveTooLarge)
	})
	t.Run("条目数超限", func(t *testing.T) {
		var te []tarEnt
		var ze []zipEnt
		for i := 0; i < 6; i++ {
			name := string(rune('a'+i)) + ".txt"
			te = append(te, tarEnt{name: name, body: "x"})
			ze = append(ze, zipEnt{name: name, body: "x"})
		}
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.tarGz(t, buildTarGz(t, te), lim), ErrArchiveTooLarge)
		x = newExtraction(t)
		x.requireRejectedAndClean(t, x.zip(t, buildZip(t, ze), lim), ErrArchiveTooLarge)
		// 目录条目同样计数。
		x = newExtraction(t)
		var dirs []tarEnt
		for i := 0; i < 6; i++ {
			dirs = append(dirs, tarEnt{name: string(rune('a'+i)) + "/", typ: tar.TypeDir})
		}
		x.requireRejectedAndClean(t, x.tarGz(t, buildTarGz(t, dirs), lim), ErrArchiveTooLarge)
	})
}

// 压缩炸弹：压缩后很小、解压后巨大。限额必须按实际解出的字节生效，不能等全部写完磁盘再说。
func TestExtractRejectsDecompressionBombs(t *testing.T) {
	const bomb = 32 << 20 // 32 MiB 的零，gzip / deflate 后只有几十 KiB
	lim := Limits{MaxFiles: 10, MaxFileSize: 1 << 20, MaxTotalSize: 2 << 20}
	zeros := strings.Repeat("\x00", bomb)

	t.Run("tar.gz 单文件炸弹", func(t *testing.T) {
		data := buildTarGz(t, []tarEnt{{name: "bomb.bin", body: zeros}})
		if len(data) > 1<<20 {
			t.Fatalf("测试前提：压缩包应当很小，实际 %d 字节", len(data))
		}
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.tarGz(t, data, lim), ErrArchiveTooLarge)
	})
	t.Run("tar.gz 多文件累计炸弹", func(t *testing.T) {
		part := strings.Repeat("\x00", 900<<10) // 每个都在单文件上限内，累计超过总上限
		data := buildTarGz(t, []tarEnt{{name: "a", body: part}, {name: "b", body: part}, {name: "c", body: part}})
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.tarGz(t, data, lim), ErrArchiveTooLarge)
	})
	t.Run("zip 单文件炸弹", func(t *testing.T) {
		data := buildZip(t, []zipEnt{{name: "bomb.bin", body: zeros}})
		if len(data) > 1<<20 {
			t.Fatalf("测试前提：压缩包应当很小，实际 %d 字节", len(data))
		}
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.zip(t, data, lim), ErrArchiveTooLarge)
	})
	t.Run("zip 多文件累计炸弹", func(t *testing.T) {
		part := strings.Repeat("\x00", 900<<10)
		data := buildZip(t, []zipEnt{{name: "a", body: part}, {name: "b", body: part}, {name: "c", body: part}})
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.zip(t, data, lim), ErrArchiveTooLarge)
	})
	t.Run("zip 头里声明的大小撒谎", func(t *testing.T) {
		// 头里声称解压后只有 10 字节，实际数据流是 32 MiB 的零。无论标准库先报格式错误还是我们的限额先触发，
		// 都必须拒绝，且不得把 32 MiB 写到磁盘上（现场必须干净）。
		var comp bytes.Buffer
		fw, err := flate.NewWriter(&comp, flate.BestCompression)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte(zeros)); err != nil {
			t.Fatal(err)
		}
		if err := fw.Close(); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateRaw(&zip.FileHeader{
			Name: "bomb.bin", Method: zip.Deflate,
			CRC32: crc32.ChecksumIEEE([]byte(zeros)), CompressedSize64: uint64(comp.Len()), UncompressedSize64: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(comp.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		x := newExtraction(t)
		err = x.zip(t, buf.Bytes(), lim)
		if err == nil {
			t.Fatal("声明大小撒谎的 zip 必须被拒绝")
		}
		if left := listDir(t, x.parent); len(left) != 0 {
			t.Fatalf("现场必须干净，实际残留 %v", left)
		}
	})
	t.Run("zip 声明的大小超限在读取前就拒绝", func(t *testing.T) {
		// 头里声明 1 PiB，数据其实很小：不应当为此去读数据，直接按声明值拒绝。
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateRaw(&zip.FileHeader{
			Name: "huge.bin", Method: zip.Store, CompressedSize64: 4, UncompressedSize64: 1 << 50,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("tiny")); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.zip(t, buf.Bytes(), lim), ErrArchiveTooLarge)
	})
	t.Run("tar 结束标记之后的垃圾数据也受总量约束", func(t *testing.T) {
		small := Limits{MaxFiles: 10, MaxFileSize: 1 << 10, MaxTotalSize: 1 << 10}
		var raw bytes.Buffer
		gz := gzip.NewWriter(&raw)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: "a", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := gz.Write(make([]byte, 16<<20)); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.tarGz(t, raw.Bytes(), small), ErrArchiveTooLarge)
	})
}

func TestExtractRejectsCorruptOrTruncatedArchives(t *testing.T) {
	data := buildTarGz(t, []tarEnt{{name: "a.txt", body: strings.Repeat("hello ", 1000)}})
	t.Run("gzip 被截断", func(t *testing.T) {
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.tarGz(t, data[:len(data)-12], roomy), ErrUnsafeArchive)
	})
	t.Run("不是 gzip", func(t *testing.T) {
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.tarGz(t, []byte("this is not gzip"), roomy), ErrUnsafeArchive)
	})
	t.Run("gzip 校验和被破坏", func(t *testing.T) {
		bad := append([]byte(nil), data...)
		bad[len(bad)-6] ^= 0xff // CRC32 区
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.tarGz(t, bad, roomy), ErrUnsafeArchive)
	})
	t.Run("不是 zip", func(t *testing.T) {
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.zip(t, []byte("PK not really"), roomy), ErrUnsafeArchive)
	})
	t.Run("zip 内容被篡改", func(t *testing.T) {
		z := buildZip(t, []zipEnt{{name: "a.txt", body: strings.Repeat("hello ", 1000)}})
		bad := append([]byte(nil), z...)
		bad[40] ^= 0xff // 落在第一个条目的压缩数据里
		x := newExtraction(t)
		if err := x.zip(t, bad, roomy); err == nil {
			t.Fatal("被篡改的 zip 必须被拒绝")
		}
		if left := listDir(t, x.parent); len(left) != 0 {
			t.Fatalf("现场必须干净，实际残留 %v", left)
		}
	})
}

func TestExtractCleansUpOnFailure(t *testing.T) {
	data := buildTarGz(t, []tarEnt{
		{name: "ok/a.txt", body: "a"},
		{name: "ok/b.txt", body: "b"},
		{name: "../evil", body: "pwn"},
	})
	t.Run("自己创建的目标目录整个删除", func(t *testing.T) {
		x := newExtraction(t)
		x.requireRejectedAndClean(t, x.tarGz(t, data, roomy), ErrUnsafeArchive)
	})
	t.Run("预先存在的空目录被清空但保留", func(t *testing.T) {
		x := newExtraction(t)
		if err := os.Mkdir(x.dest, 0o755); err != nil {
			t.Fatal(err)
		}
		err := x.tarGz(t, data, roomy)
		if !errors.Is(err, ErrUnsafeArchive) {
			t.Fatalf("期望 ErrUnsafeArchive，实际 %v", err)
		}
		if left := listDir(t, x.dest); len(left) != 0 {
			t.Fatalf("目标目录应被清空，实际残留 %v", left)
		}
		if left := listDir(t, x.parent); len(left) != 1 || left[0] != "out" {
			t.Fatalf("父目录应只剩 out，实际 %v", left)
		}
	})
}

func TestExtractDestinationRules(t *testing.T) {
	good := buildTarGz(t, []tarEnt{{name: "a.txt", body: "a"}})
	t.Run("非空目录被拒绝且不改动已有内容", func(t *testing.T) {
		x := newExtraction(t)
		if err := os.MkdirAll(x.dest, 0o755); err != nil {
			t.Fatal(err)
		}
		keep := filepath.Join(x.dest, "keep.txt")
		if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := x.tarGz(t, good, roomy); err == nil {
			t.Fatal("非空目标目录必须被拒绝")
		}
		if b, err := os.ReadFile(keep); err != nil || string(b) != "keep" {
			t.Fatalf("已有文件被改动: %q %v", b, err)
		}
		if left := listDir(t, x.dest); len(left) != 1 {
			t.Fatalf("不得在非空目录里留下东西: %v", left)
		}
	})
	t.Run("目标是普通文件", func(t *testing.T) {
		x := newExtraction(t)
		if err := os.WriteFile(x.dest, []byte("f"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := x.tarGz(t, good, roomy); err == nil {
			t.Fatal("目标是文件必须被拒绝")
		}
		if b, err := os.ReadFile(x.dest); err != nil || string(b) != "f" {
			t.Fatalf("目标文件被改动: %q %v", b, err)
		}
	})
	t.Run("目标是指向目录的符号链接", func(t *testing.T) {
		x := newExtraction(t)
		real := filepath.Join(x.parent, "real")
		if err := os.Mkdir(real, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, x.dest); err != nil {
			t.Skipf("本机不能创建符号链接: %v", err)
		}
		if err := x.tarGz(t, good, roomy); err == nil {
			t.Fatal("符号链接目标必须被拒绝")
		}
		if left := listDir(t, real); len(left) != 0 {
			t.Fatalf("链接指向的目录被写入: %v", left)
		}
	})
	t.Run("空目标路径", func(t *testing.T) {
		if err := ExtractTarGz(bytes.NewReader(good), "", roomy); err == nil {
			t.Fatal("空目标路径必须被拒绝")
		}
	})
}

func TestExtractLimitsMustBePositive(t *testing.T) {
	good := buildTarGz(t, []tarEnt{{name: "a.txt", body: "a"}})
	for _, l := range []Limits{
		{}, {MaxFiles: 1, MaxFileSize: 1}, {MaxFiles: 1, MaxTotalSize: 1}, {MaxFileSize: 1, MaxTotalSize: 1},
		{MaxFiles: -1, MaxFileSize: 1, MaxTotalSize: 1}, {MaxFiles: 1, MaxFileSize: -1, MaxTotalSize: 1},
		{MaxFiles: 1, MaxFileSize: 1, MaxTotalSize: 1 << 62},
	} {
		x := newExtraction(t)
		if err := x.tarGz(t, good, l); !errors.Is(err, ErrInvalidLimits) {
			t.Errorf("限额 %+v 应报 ErrInvalidLimits，实际 %v", l, err)
		}
		if err := x.zip(t, buildZip(t, []zipEnt{{name: "a", body: "a"}}), l); !errors.Is(err, ErrInvalidLimits) {
			t.Errorf("zip 限额 %+v 应报 ErrInvalidLimits，实际 %v", l, err)
		}
		if left := listDir(t, x.parent); len(left) != 0 {
			t.Errorf("限额非法时不得创建目标目录: %v", left)
		}
	}
	if err := DefaultLimits().validate(); err != nil {
		t.Errorf("默认限额必须合法: %v", err)
	}
}

func TestExtractFileDispatch(t *testing.T) {
	dir := t.TempDir()
	tgz := filepath.Join(dir, "a.tar.gz")
	zp := filepath.Join(dir, "a.zip")
	if err := os.WriteFile(tgz, buildTarGz(t, []tarEnt{{name: "t.txt", body: "T"}}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(zp, buildZip(t, []zipEnt{{name: "z.txt", body: "Z"}}), 0o644); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := Extract(tgz, "tar.gz", filepath.Join(out, "t"), roomy); err != nil {
		t.Fatal(err)
	}
	if err := Extract(zp, "zip", filepath.Join(out, "z"), roomy); err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, filepath.Join(out, "t")); got["t.txt"] != "T" {
		t.Errorf("tar.gz 解压结果 %v", got)
	}
	if got := readTree(t, filepath.Join(out, "z")); got["z.txt"] != "Z" {
		t.Errorf("zip 解压结果 %v", got)
	}
	// 格式与内容不符、不支持的格式、不存在的文件、目录都必须拒绝，且不创建目标目录。
	for _, c := range []struct {
		name, path, format string
		want               error
	}{
		{"tar.gz 当 zip 解", tgz, "zip", ErrUnsafeArchive},
		{"zip 当 tar.gz 解", zp, "tar.gz", ErrUnsafeArchive},
		{"exe 不可解压", tgz, "exe", ErrUnsupportedFormat},
		{"dmg 不可解压", tgz, "dmg", ErrUnsupportedFormat},
		{"deb 不可解压", tgz, "deb", ErrUnsupportedFormat},
		{"空格式", tgz, "", ErrUnsupportedFormat},
		{"大小写敏感", tgz, "TAR.GZ", ErrUnsupportedFormat},
		{"目录不是压缩包", dir, "tar.gz", ErrUnsafeArchive},
	} {
		dest := filepath.Join(t.TempDir(), "out")
		err := Extract(c.path, c.format, dest, roomy)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: 期望 %v，实际 %v", c.name, c.want, err)
		}
		if _, statErr := os.Lstat(dest); statErr == nil {
			t.Errorf("%s: 失败后目标目录不应存在", c.name)
		}
	}
	if err := Extract(filepath.Join(dir, "missing"), "zip", filepath.Join(out, "m"), roomy); err == nil {
		t.Error("不存在的压缩包必须报错")
	}
}

// 标准库的 tar.Writer 写不出“以 / 结尾的普通文件条目”，这里把目录条目的类型字节改成普通文件并重算校验和。
func TestExtractRejectsRegularEntryWithTrailingSlash(t *testing.T) {
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	if err := tw.WriteHeader(&tar.Header{Name: "d/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	blk := raw.Bytes()
	blk[156] = tar.TypeReg
	for i := 148; i < 156; i++ {
		blk[i] = ' '
	}
	sum := 0
	for _, b := range blk[:512] {
		sum += int(b)
	}
	copy(blk[148:156], []byte(fmt.Sprintf("%06o\x00 ", sum)))
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(blk); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	x := newExtraction(t)
	x.requireRejectedAndClean(t, x.tarGz(t, gzBuf.Bytes(), roomy), ErrUnsafeArchive)
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// 归档头里的声明大小撒谎时，实际落盘的字节数也不能超过限额：直接驱动 writeFile，声明 10 字节，实际数据流是 64 MiB 的零，
// 并在清理之前检查磁盘上的文件大小（失败后的现场清理不能掩盖“已经写了多少”）。
func TestWriteFileBoundsActualBytesRegardlessOfDeclaredSize(t *testing.T) {
	lim := Limits{MaxFiles: 1, MaxFileSize: 1000, MaxTotalSize: 5000}
	dest := filepath.Join(t.TempDir(), "out")
	x, err := newExtractor(dest, lim)
	if err != nil {
		t.Fatal(err)
	}
	err = x.writeFile("big", "big", 0o644, 10, io.LimitReader(zeroReader{}, 64<<20))
	if !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("期望 ErrArchiveTooLarge，实际 %v", err)
	}
	st, err := os.Stat(filepath.Join(dest, "big"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() > lim.MaxFileSize+1 {
		t.Fatalf("磁盘上已写入 %d 字节，超过单文件上限 %d（只允许多探测 1 字节）", st.Size(), lim.MaxFileSize)
	}
	// 总量同理：剩余预算比单文件上限更紧时按剩余预算截断。
	x.total = lim.MaxTotalSize - 100
	err = x.writeFile("big2", "big2", 0o644, 0, io.LimitReader(zeroReader{}, 64<<20))
	if !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("期望 ErrArchiveTooLarge，实际 %v", err)
	}
	if st, err := os.Stat(filepath.Join(dest, "big2")); err != nil || st.Size() > 101 {
		t.Fatalf("总量剩余 100 字节时磁盘上的文件应不超过 101 字节: %v %v", st, err)
	}
}

func TestExtractRejectsEncryptedZipEntries(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateRaw(&zip.FileHeader{Name: "secret.txt", Method: zip.Store, Flags: 0x1, CompressedSize64: 4, UncompressedSize64: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	x := newExtraction(t)
	x.requireRejectedAndClean(t, x.zip(t, buf.Bytes(), roomy), ErrUnsafeArchive)
}

// 权限归一是纯函数，不依赖宿主文件系统，Windows 上也能验证（落盘后的权限位见 TestExtractNormalizesModes，只在 POSIX 上跑）。
func TestFileModeNormalization(t *testing.T) {
	for in, want := range map[int64]fs.FileMode{
		0o777: 0o755, 0o755: 0o755, 0o100: 0o755, 0o010: 0o755, 0o001: 0o755,
		0o644: 0o644, 0o666: 0o644, 0o600: 0o644, 0o400: 0o644, 0o000: 0o644,
	} {
		if got := fileMode(in); got != want {
			t.Errorf("fileMode(%#o) = %#o，期望 %#o", in, got, want)
		}
	}
}

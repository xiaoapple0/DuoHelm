package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// elfSpec 描述一个手工构造的最小 ELF64 小端文件：program header 的类型列表，以及可选的 DT_NEEDED 库名。
type elfSpec struct {
	progTypes []uint32
	needed    []string
}

const (
	ptLoad    = 1
	ptDynamic = 2
	ptInterp  = 3
)

// buildELF 构造文件。有 needed 时带 .dynstr / .dynamic / .shstrtab 三个节，让 debug/elf 的 ImportedLibraries 能读出 DT_NEEDED。
func buildELF(spec elfSpec) []byte {
	le := binary.LittleEndian
	phnum := len(spec.progTypes)
	phoff := 64
	dataOff := phoff + phnum*56

	var dynstr bytes.Buffer
	dynstr.WriteByte(0)
	var dynamic bytes.Buffer
	for _, lib := range spec.needed {
		off := dynstr.Len()
		dynstr.WriteString(lib)
		dynstr.WriteByte(0)
		_ = binary.Write(&dynamic, le, [2]uint64{1, uint64(off)}) // DT_NEEDED
	}
	_ = binary.Write(&dynamic, le, [2]uint64{0, 0}) // DT_NULL
	shstr := []byte("\x00.dynstr\x00.dynamic\x00.shstrtab\x00")
	nameDynstr, nameDynamic, nameShstr := uint32(1), uint32(9), uint32(18)

	body := bytes.Buffer{}
	offDynstr := dataOff + body.Len()
	body.Write(dynstr.Bytes())
	offDynamic := dataOff + body.Len()
	body.Write(dynamic.Bytes())
	offShstr := dataOff + body.Len()
	body.Write(shstr)
	shoff := dataOff + body.Len()
	shnum := 0
	if len(spec.needed) > 0 {
		shnum = 4
	} else {
		body.Reset() // 没有节：不放数据
		shoff = 0
	}

	var out bytes.Buffer
	hdr := make([]byte, 64)
	copy(hdr, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0})
	le.PutUint16(hdr[16:], 2)  // ET_EXEC
	le.PutUint16(hdr[18:], 62) // EM_X86_64
	le.PutUint32(hdr[20:], 1)
	le.PutUint64(hdr[32:], uint64(phoff))
	le.PutUint64(hdr[40:], uint64(shoff))
	le.PutUint16(hdr[52:], 64)
	le.PutUint16(hdr[54:], 56)
	le.PutUint16(hdr[56:], uint16(phnum))
	le.PutUint16(hdr[58:], 64)
	le.PutUint16(hdr[60:], uint16(shnum))
	if shnum > 0 {
		le.PutUint16(hdr[62:], 3) // shstrndx
	}
	out.Write(hdr)
	for _, pt := range spec.progTypes {
		ph := make([]byte, 56)
		le.PutUint32(ph[0:], pt)
		out.Write(ph)
	}
	out.Write(body.Bytes())
	if shnum > 0 {
		sh := func(name, typ uint32, off, size int, link uint32) {
			b := make([]byte, 64)
			le.PutUint32(b[0:], name)
			le.PutUint32(b[4:], typ)
			le.PutUint64(b[24:], uint64(off))
			le.PutUint64(b[32:], uint64(size))
			le.PutUint32(b[40:], link)
			out.Write(b)
		}
		sh(0, 0, 0, 0, 0)
		sh(nameDynstr, 3, offDynstr, dynstr.Len(), 0)    // SHT_STRTAB
		sh(nameDynamic, 6, offDynamic, dynamic.Len(), 1) // SHT_DYNAMIC，link → .dynstr
		sh(nameShstr, 3, offShstr, len(shstr), 0)        // .shstrtab
	}
	return out.Bytes()
}

func writeTemp(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bin")
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckStaticELF(t *testing.T) {
	cases := []struct {
		name    string
		spec    *elfSpec // nil：不是 ELF
		wantErr string   // 空表示应通过
	}{
		{"静态：只有 PT_LOAD", &elfSpec{progTypes: []uint32{ptLoad}}, ""},
		{"动态加载器 PT_INTERP", &elfSpec{progTypes: []uint32{ptInterp, ptLoad}}, "PT_INTERP"},
		{"DT_NEEDED 依赖共享库", &elfSpec{progTypes: []uint32{ptLoad, ptDynamic}, needed: []string{"libX11.so.6"}}, "libX11.so.6"},
		{"有 .dynamic 但没有 DT_NEEDED（静态 PIE）", &elfSpec{progTypes: []uint32{ptLoad, ptDynamic}, needed: nil}, ""},
		{"不是 ELF", nil, "不是可解析的 ELF"},
	}
	for _, c := range cases {
		var b []byte
		if c.spec == nil {
			b = []byte("MZ 这不是 ELF")
		} else {
			b = buildELF(*c.spec)
		}
		detail, err := checkStaticELF(writeTemp(t, b))
		if c.wantErr == "" {
			if err != nil {
				t.Errorf("%s：不应失败：%v", c.name, err)
			} else if !strings.Contains(detail, "无 PT_INTERP") {
				t.Errorf("%s：detail=%q", c.name, detail)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s：err=%v，期望含 %q", c.name, err, c.wantErr)
		}
	}
	if _, err := checkStaticELF(filepath.Join(t.TempDir(), "不存在")); err == nil {
		t.Error("文件不存在必须失败：读不出来不等于静态")
	}
}

func TestGraphicsPackages(t *testing.T) {
	list := "base-files\nbash\nlibc6\nlibx11-6\nlibxcb1\nxauth\nlibwayland-client0\nlibgtk-3-0\nlibwebkit2gtk-4.1-0\ntmux\nlibevent-core-2.1-7\nopenssh-server\nlibxkbcommon0\nx11-common\nmesa-vulkan-drivers\nlibjq1\njq\nlibonig5\nlibexpat1\nlibglib2.0-0\n"
	got := graphicsPackages(list)
	want := []string{"libx11-6", "libxcb1", "xauth", "libwayland-client0", "libgtk-3-0", "libwebkit2gtk-4.1-0", "libxkbcommon0", "x11-common", "mesa-vulkan-drivers"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if g := graphicsPackages("base-files\nbash\ntmux\nopenssh-server\nopenssh-client\njq\nlibc6\nlibevent-core-2.1-7\nlibutempter0\nncurses-base\nlibtinfo6\n"); len(g) != 0 {
		t.Errorf("最小容器 + ssh + tmux + jq 不应命中：%v", g)
	}
}

func TestGraphicsEnv(t *testing.T) {
	got := graphicsEnv([]string{"PATH=/bin", "DISPLAY=:0", "WAYLAND_DISPLAY=wayland-0", "DISPLAYX=1", "NOT_DISPLAY=1"})
	if !slices.Equal(got, []string{"DISPLAY", "WAYLAND_DISPLAY"}) {
		t.Errorf("got %v", got)
	}
	if g := graphicsEnv([]string{"DISPLAY=", "PATH=/bin"}); len(g) != 0 {
		t.Errorf("空值不算已设置：%v", g)
	}
}

func TestProcStatusKB(t *testing.T) {
	st := "Name:\tduohelm\nVmPeak:\t  1234 kB\nVmHWM:\t   900 kB\nVmRSS:\t   812 kB\nVmRSSx:\t 1 kB\nThreads:\t7\n"
	if v, err := procStatusKB(st, "VmRSS"); err != nil || v != 812 {
		t.Errorf("VmRSS = %d, %v", v, err)
	}
	if v, err := procStatusKB(st, "VmHWM"); err != nil || v != 900 {
		t.Errorf("VmHWM = %d, %v", v, err)
	}
	if _, err := procStatusKB(st, "VmSwap"); err == nil {
		t.Error("缺少的字段必须报错，不能当作 0")
	}
	if _, err := procStatusKB("", "VmRSS"); err == nil {
		t.Error("空内容必须报错，不能当作 0")
	}
}

func TestSharedObjects(t *testing.T) {
	static := "00400000-00800000 r-xp 00000000 08:01 123 /usr/local/bin/duohelm\n7ffd0000-7ffd2000 rw-p 00000000 00:00 0 [stack]\n7ffd3000-7ffd4000 r-xp 00000000 00:00 0 [vdso]\n"
	if so := sharedObjects(static); len(so) != 0 {
		t.Errorf("静态进程不应有共享库：%v", so)
	}
	dyn := static + "7f00-7f01 r-xp 00000000 08:01 9 /lib/x86_64-linux-gnu/libc.so.6\n7f02-7f03 r--p 00000000 08:01 9 /lib/x86_64-linux-gnu/libc.so.6\n7f04-7f05 r-xp 0 08:01 5 /usr/lib/libfoo.so\n"
	got := sharedObjects(dyn)
	if !slices.Equal(got, []string{"/lib/x86_64-linux-gnu/libc.so.6", "/usr/lib/libfoo.so"}) {
		t.Errorf("got %v", got)
	}
}

package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mkExe 在 dir 下建一个假可执行文件并返回其路径。
func mkExe(t testing.TB, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "duohelm")
	writeFile(t, p, []byte("bin"), 0o755)
	return p
}

func mkMarker(t testing.TB, dir, content string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, ChannelMarkerName), []byte(content), 0o644)
}

func TestDetectChannelFromMarker(t *testing.T) {
	for _, tc := range []struct {
		content, goos, want string
	}{
		{"archive", "linux", ChannelArchive},
		{"archive\n", "windows", ChannelArchive},
		{"archive\r\n", "darwin", ChannelArchive},
		{"nsis\n", "windows", ChannelNSIS},
		{"deb\n", "linux", ChannelDeb},
	} {
		dir := t.TempDir()
		exe := mkExe(t, dir)
		mkMarker(t, dir, tc.content)
		d, err := detectChannel(exe, tc.goos)
		if err != nil {
			t.Fatalf("%q/%s: %v", tc.content, tc.goos, err)
		}
		if d.Channel != tc.want || d.Source != "marker" || d.BundlePath != "" {
			t.Errorf("%q/%s: 结果不符 %+v", tc.content, tc.goos, d)
		}
		if want, _ := filepath.EvalSymlinks(exe); d.ExePath != want {
			t.Errorf("ExePath 应是已解析的绝对路径 %q，实际 %q", want, d.ExePath)
		}
	}
}

// 判不出渠道必须报错，绝不默认当作 archive：未知不等于可以随意替换。
func TestDetectChannelUnknownIsErrorNotArchive(t *testing.T) {
	dir := t.TempDir()
	exe := mkExe(t, dir)
	for _, goos := range []string{"linux", "windows", "darwin"} {
		d, err := detectChannel(exe, goos)
		if !errors.Is(err, ErrUnknownChannel) || d.Channel != "" {
			t.Errorf("%s：没有标记也没有位置特征应返回 ErrUnknownChannel，实际 %+v %v", goos, d, err)
		}
	}
}

func TestDetectChannelRejectsMalformedMarkers(t *testing.T) {
	big := strings.Repeat("a", maxMarkerSize+1)
	for name, content := range map[string]string{
		"空文件":     "",
		"只有换行":    "\n",
		"大小写不符":   "Archive",
		"多余的词":    "archive extra",
		"尾部空格":    "archive ",
		"两行":      "archive\ndeb\n",
		"含 NUL":   "archive\x00",
		"未知渠道":    "appimage",
		"超过大小上限":  big,
		"前导空白":    " archive",
		"两个换行结尾":  "archive\n\n",
		"CR 单独结尾": "archive\r",
	} {
		dir := t.TempDir()
		exe := mkExe(t, dir)
		mkMarker(t, dir, content)
		if d, err := detectChannel(exe, "linux"); !errors.Is(err, ErrUnknownChannel) {
			t.Errorf("%s：内容 %q 应被拒绝，实际 %+v %v", name, content, d, err)
		}
	}
}

func TestDetectChannelMarkerMustBeRegularFile(t *testing.T) {
	dir := t.TempDir()
	exe := mkExe(t, dir)
	if err := os.Mkdir(filepath.Join(dir, ChannelMarkerName), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := detectChannel(exe, "linux"); !errors.Is(err, ErrUnknownChannel) {
		t.Fatalf("标记是目录应被拒绝，实际 %v", err)
	}
}

func TestDetectChannelRejectsMissingOrNonRegularExe(t *testing.T) {
	dir := t.TempDir()
	if _, err := detectChannel(filepath.Join(dir, "nope"), "linux"); !errors.Is(err, ErrUnknownChannel) {
		t.Errorf("不存在的可执行文件应被拒绝，实际 %v", err)
	}
	if _, err := detectChannel(dir, "linux"); !errors.Is(err, ErrUnknownChannel) {
		t.Errorf("目录不是可执行文件，实际 %v", err)
	}
}

func TestDetectChannelResolvesSymlinkedExe(t *testing.T) {
	real, link := t.TempDir(), t.TempDir()
	exe := mkExe(t, real)
	mkMarker(t, real, "archive")
	if err := os.Symlink(exe, filepath.Join(link, "duohelm")); err != nil {
		t.Skipf("Not run: 当前环境不能创建符号链接（%v）", err)
	}
	d, err := detectChannel(filepath.Join(link, "duohelm"), "linux")
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(exe); d.ExePath != want {
		t.Fatalf("应解析到真实路径 %q（标记在真实文件旁），实际 %q", want, d.ExePath)
	}
}

// .app 包内的二进制：没有标记时按结构判定为 macos-app；Resources 里的标记与 MacOS 里的标记都被识别，互相矛盾则拒绝。
func TestDetectChannelMacOSApp(t *testing.T) {
	newApp := func(t *testing.T) (app, exe string) {
		root := t.TempDir()
		app = filepath.Join(root, "DuoHelm.app")
		exe = mkExe(t, filepath.Join(app, "Contents", "MacOS"))
		return app, exe
	}
	t.Run("结构即渠道", func(t *testing.T) {
		app, exe := newApp(t)
		d, err := detectChannel(exe, "darwin")
		if err != nil {
			t.Fatal(err)
		}
		want, _ := filepath.EvalSymlinks(app)
		if d.Channel != ChannelMacOSApp || d.Source != "location" || d.BundlePath != want {
			t.Fatalf("结果不符 %+v", d)
		}
	})
	t.Run("Resources 里的标记", func(t *testing.T) {
		app, exe := newApp(t)
		mkMarker(t, filepath.Join(app, "Contents", "Resources"), "macos-app\n")
		d, err := detectChannel(exe, "darwin")
		if err != nil || d.Channel != ChannelMacOSApp || d.Source != "marker" {
			t.Fatalf("结果不符 %+v %v", d, err)
		}
	})
	t.Run("两处标记互相矛盾", func(t *testing.T) {
		app, exe := newApp(t)
		mkMarker(t, filepath.Join(app, "Contents", "Resources"), "macos-app")
		mkMarker(t, filepath.Dir(exe), "archive")
		if _, err := detectChannel(exe, "darwin"); !errors.Is(err, ErrUnknownChannel) {
			t.Fatalf("矛盾的标记应被拒绝，实际 %v", err)
		}
	})
	t.Run("标记说 archive 但装在 .app 里", func(t *testing.T) {
		_, exe := newApp(t)
		mkMarker(t, filepath.Dir(exe), "archive")
		if _, err := detectChannel(exe, "darwin"); !errors.Is(err, ErrUnknownChannel) {
			t.Fatalf("标记与位置矛盾应被拒绝，实际 %v", err)
		}
	})
	t.Run("标记说 macos-app 但不在 .app 里", func(t *testing.T) {
		dir := t.TempDir()
		exe := mkExe(t, dir)
		mkMarker(t, dir, "macos-app")
		if _, err := detectChannel(exe, "darwin"); !errors.Is(err, ErrUnknownChannel) {
			t.Fatalf("应被拒绝，实际 %v", err)
		}
	})
	t.Run("非 darwin 不按 .app 结构判定", func(t *testing.T) {
		_, exe := newApp(t)
		if _, err := detectChannel(exe, "linux"); !errors.Is(err, ErrUnknownChannel) {
			t.Fatalf("linux 上的 .app 目录结构不是 macos-app，实际 %v", err)
		}
	})
	t.Run("名字只是 .app 或不在 Contents/MacOS 下", func(t *testing.T) {
		root := t.TempDir()
		exe1 := mkExe(t, filepath.Join(root, ".app", "Contents", "MacOS"))
		exe2 := mkExe(t, filepath.Join(root, "X.app", "Contents", "Other"))
		for _, exe := range []string{exe1, exe2} {
			if _, err := detectChannel(exe, "darwin"); !errors.Is(err, ErrUnknownChannel) {
				t.Errorf("%s 不应被判为 macos-app，实际 %v", exe, err)
			}
		}
	})
}

// 渠道与操作系统不符一律拒绝：nsis 只能在 windows，macos-app 只能在 darwin，deb 只能在 linux。
func TestDetectChannelRejectsChannelOnWrongOS(t *testing.T) {
	for _, tc := range []struct{ marker, goos string }{
		{"nsis", "linux"}, {"nsis", "darwin"}, {"deb", "windows"}, {"deb", "darwin"}, {"macos-app", "linux"}, {"macos-app", "windows"},
	} {
		dir := t.TempDir()
		exe := mkExe(t, dir)
		mkMarker(t, dir, tc.marker)
		if _, err := detectChannel(exe, tc.goos); !errors.Is(err, ErrUnknownChannel) {
			t.Errorf("%s 渠道在 %s 上应被拒绝，实际 %v", tc.marker, tc.goos, err)
		}
	}
}

// deb 的位置特征只认 dpkg 管理的系统目录；/usr/local 与用户目录不是。位置判定函数是纯函数，用合成路径直接核对。
func TestIsDebLocation(t *testing.T) {
	for p, want := range map[string]bool{
		"/usr/bin/duohelm":           true,
		"/usr/sbin/duohelm":          true,
		"/usr/lib/duohelm/duohelm":   true,
		"/usr/local/bin/duohelm":     false,
		"/usr/bin":                   false,
		"/usr/binx/duohelm":          false,
		"/home/u/usr/bin/duohelm":    false,
		"/opt/duohelm/duohelm":       false,
		"/home/u/duohelm/duohelm":    false,
		"/usr/libexec/duohelm":       false,
		"C:/Program Files/D/duohelm": false,
		"/usr/share/duohelm/duohelm": false,
		"/usr/lib64/duohelm/duohelm": false,
		"relative/usr/bin/duohelm":   false,
		"/USR/bin/duohelm":           false,
		"":                           false,
	} {
		if got := isDebLocation(p); got != want {
			t.Errorf("isDebLocation(%q) = %v，期望 %v", p, got, want)
		}
	}
}

func TestNewInstallerPicksImplementationPerChannel(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "duohelm")
	for _, tc := range []struct {
		d    Detection
		want any
	}{
		{Detection{Channel: ChannelArchive, ExePath: exe}, &ArchiveInstaller{}},
		{Detection{Channel: ChannelNSIS, ExePath: exe}, &NSISInstaller{}},
		{Detection{Channel: ChannelDeb, ExePath: exe}, &DebInstaller{}},
		{Detection{Channel: ChannelMacOSApp, ExePath: exe, BundlePath: "/Applications/D.app"}, &MacOSAppInstaller{}},
	} {
		got, err := NewInstaller(tc.d, InstallerOptions{DebPackage: "duohelm"})
		if err != nil {
			t.Fatalf("%s: %v", tc.d.Channel, err)
		}
		if got.Channel() != tc.d.Channel {
			t.Errorf("Channel() = %q，期望 %q", got.Channel(), tc.d.Channel)
		}
		if gt, wt := fmt.Sprintf("%T", got), fmt.Sprintf("%T", tc.want); gt != wt {
			t.Errorf("%s：类型 %s，期望 %s", tc.d.Channel, gt, wt)
		}
	}
	for name, d := range map[string]Detection{
		"未知渠道":           {Channel: "appimage", ExePath: exe},
		"空渠道":            {Channel: "", ExePath: exe},
		"缺可执行文件路径":       {Channel: ChannelArchive},
		"macos-app 缺包路径": {Channel: ChannelMacOSApp, ExePath: exe},
	} {
		if inst, err := NewInstaller(d, InstallerOptions{}); err == nil || inst != nil {
			t.Errorf("%s：应被拒绝，实际 %v %v", name, inst, err)
		}
	}
	if _, err := NewInstaller(Detection{Channel: "x", ExePath: exe}, InstallerOptions{}); !errors.Is(err, ErrUnknownChannel) {
		t.Errorf("未知渠道应返回 ErrUnknownChannel，实际 %v", err)
	}
}

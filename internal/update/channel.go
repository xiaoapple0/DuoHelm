package update

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// 安装渠道判定（Issue #87 P8.2b-2）：更新器必须知道“当前这份二进制是怎样装上的”，才能选对替换策略——
// 对 deb 装的二进制重命名替换会让 dpkg 数据库与磁盘不一致，对 .app 包内单个文件替换会破坏代码签名与公证。
//
// 判定依据，按优先级：
//  1. 安装标记文件 [ChannelMarkerName]：安装时由打包脚本写入，内容就是渠道名（archive / nsis / macos-app / deb）加可选的结尾换行；
//     查找位置是可执行文件所在目录，macOS 包内另查 <包>/Contents/Resources（往 Contents/MacOS 里放额外文件会破坏代码签名的封印）。
//  2. 可执行文件位置，仅限结构上没有歧义的两种：位于 <名>.app/Contents/MacOS/ 之下（macos-app，仅 darwin），
//     位于 /usr/bin、/usr/sbin 或 /usr/lib/ 之下（deb，仅 linux；用户自行解压的压缩包不会在 dpkg 管理的系统目录里）。
//     archive 与 nsis 没有这类位置特征，只能靠标记文件。
//
// 判不出来就报错 [ErrUnknownChannel]，绝不默认当作 archive（“未知”不等于“可随意替换”）。以下情况同样报错而不是择一而从：
// 标记文件不是普通文件、内容不是四个渠道名之一或超过 [maxMarkerSize]；标记与位置特征矛盾（标记说 archive 但装在 .app 包里）；
// 标记渠道与操作系统不符（nsis 只能在 windows，macos-app 只能在 darwin，deb 只能在 linux）；
// 同一目录与 Resources 里的标记互相矛盾。可执行文件本身必须是普通文件，符号链接先被解析到真实路径再判定。

// ChannelMarkerName 是安装标记文件的文件名。
const ChannelMarkerName = ".duohelm-install-channel"

const maxMarkerSize = 64

// ErrUnknownChannel 表示无法确定安装渠道，或标记与位置、操作系统互相矛盾。此时不应自动更新。
var ErrUnknownChannel = errors.New("无法确定安装渠道")

// Detection 是渠道判定的结果。
type Detection struct {
	Channel string
	// Source 是判定依据："marker"（标记文件）或 "location"（可执行文件位置）。
	Source string
	// ExePath 是已解析符号链接的可执行文件绝对路径。
	ExePath string
	// BundlePath 仅 macos-app 渠道有值：包含 ExePath 的 .app 目录。
	BundlePath string
}

// DetectCurrent 判定当前进程的可执行文件。
func DetectCurrent() (Detection, error) {
	exe, err := os.Executable()
	if err != nil {
		return Detection{}, fmt.Errorf("%w: 读取当前可执行文件路径: %v", ErrUnknownChannel, err)
	}
	return DetectChannel(exe)
}

// DetectChannel 判定 exePath 指向的可执行文件的安装渠道，规则见本文件顶部。
func DetectChannel(exePath string) (Detection, error) { return detectChannel(exePath, runtime.GOOS) }

func detectChannel(exePath, goos string) (Detection, error) {
	fail := func(format string, args ...any) (Detection, error) {
		return Detection{}, fmt.Errorf("%w: %s", ErrUnknownChannel, fmt.Sprintf(format, args...))
	}
	abs, err := filepath.Abs(exePath)
	if err != nil {
		return fail("路径 %q 无法转为绝对路径: %v", exePath, err)
	}
	exe, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return fail("解析可执行文件 %q: %v", exePath, err)
	}
	if st, err := os.Stat(exe); err != nil || !st.Mode().IsRegular() {
		return fail("%q 不是普通文件", exe)
	}

	bundle, inBundle := enclosingApp(exe)
	d := Detection{ExePath: exe}

	marker, found, err := readMarker(filepath.Dir(exe))
	if err != nil {
		return fail("%v", err)
	}
	if inBundle {
		resMarker, resFound, err := readMarker(filepath.Join(bundle, "Contents", "Resources"))
		if err != nil {
			return fail("%v", err)
		}
		if resFound && found && resMarker != marker {
			return fail("%s 与 Contents/Resources 里的标记互相矛盾（%q 与 %q）", ChannelMarkerName, marker, resMarker)
		}
		if resFound && !found {
			marker, found = resMarker, true
		}
	}

	locChannel := ""
	switch {
	case inBundle && goos == "darwin":
		locChannel = ChannelMacOSApp
	case goos == "linux" && isDebLocation(filepath.ToSlash(exe)):
		locChannel = ChannelDeb
	}

	switch {
	case found:
		d.Channel, d.Source = marker, "marker"
		if locChannel != "" && locChannel != marker {
			return fail("标记声明 %q，但可执行文件位置 %q 属于 %q", marker, exe, locChannel)
		}
	case locChannel != "":
		d.Channel, d.Source = locChannel, "location"
	default:
		return fail("%q 旁没有 %s，位置也没有可判定的特征", exe, ChannelMarkerName)
	}
	if want := channelOS[d.Channel]; want != "" && want != goos {
		return fail("渠道 %q 只能用于 %s，当前是 %s", d.Channel, want, goos)
	}
	if d.Channel == ChannelMacOSApp {
		if !inBundle {
			return fail("渠道 macos-app 要求可执行文件位于 <名>.app/Contents/MacOS/ 之下，实际是 %q", exe)
		}
		d.BundlePath = bundle
	}
	return d, nil
}

// channelOS 记录只能用于单一操作系统的渠道；archive 不受限。
var channelOS = map[string]string{ChannelNSIS: "windows", ChannelMacOSApp: "darwin", ChannelDeb: "linux"}

// enclosingApp 返回 exe 所在的 <名>.app（要求 exe 位于其 Contents/MacOS/ 下，任意深度）。
func enclosingApp(exe string) (string, bool) {
	dir := filepath.Dir(exe)
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		if filepath.Base(dir) == "MacOS" && filepath.Base(parent) == "Contents" {
			app := filepath.Dir(parent)
			if strings.HasSuffix(app, ".app") && len(filepath.Base(app)) > len(".app") {
				return app, true
			}
		}
		dir = parent
	}
}

// isDebLocation 判断（已转成正斜杠的）路径是否在 dpkg 管理的系统目录下。/usr/local 不属于它。
func isDebLocation(p string) bool {
	for _, prefix := range []string{"/usr/bin/", "/usr/sbin/", "/usr/lib/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// readMarker 读 dir 下的标记文件。found 为 false 表示文件不存在；其他任何异常都是错误（不当作“没有标记”）。
func readMarker(dir string) (channel string, found bool, err error) {
	path := filepath.Join(dir, ChannelMarkerName)
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("读取 %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return "", false, fmt.Errorf("%s 不是普通文件", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, fmt.Errorf("打开 %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxMarkerSize+1))
	if err != nil {
		return "", false, fmt.Errorf("读取 %s: %w", path, err)
	}
	if len(b) > maxMarkerSize {
		return "", false, fmt.Errorf("%s 超过 %d 字节", path, maxMarkerSize)
	}
	// 只接受恰好一个结尾换行（LF 或 CRLF）；单独的 CR 或多个换行都不是合法标记。
	s := string(b)
	if strings.HasSuffix(s, "\r\n") {
		s = strings.TrimSuffix(s, "\r\n")
	} else {
		s = strings.TrimSuffix(s, "\n")
	}
	if !validChannels[s] {
		return "", false, fmt.Errorf("%s 的内容 %q 不是已知渠道", path, s)
	}
	return s, true, nil
}

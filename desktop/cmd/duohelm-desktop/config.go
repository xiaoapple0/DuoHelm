package main

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// uniqueID 是 Wails 单实例标识。Linux 上它被直接用作 D-Bus 总线名的前缀，必须是合法的 D-Bus 名称
// （点分、每段非空且不以数字开头）；单测 TestUniqueIDIsValidDBusName 锁定它。
const uniqueID = "cn.duohelm.desktop"

// 页面与 /api/ 的承载方式（--proxy-mode；auto 在 [resolveProxyMode] 里解析成后两者之一）。
const (
	proxyAuto     = "auto"
	proxyWails    = "wails"    // Wails 资源处理器：macOS / Linux 不缓冲流式响应
	proxyLoopback = "loopback" // 本机回环 HTTP 服务：绕开 Wails v3.1.0 在 Windows 上整体缓冲响应的问题
)

// 关窗驻留托盘的做法（--close-mode）。
const (
	closeDestroy = "destroy" // 销毁窗口与 WebView，唤醒时重建
	closeHide    = "hide"    // 只隐藏窗口
)

// version 是 --version 打印的版本，发布构建经 -ldflags "-X main.version=..." 覆盖。
var version = "dev"

// config 是解析并校验后的命令行配置；所有路径都已是绝对路径。
type config struct {
	DataDir     string
	DaemonBin   string
	PluginsDir  string // 空表示不传给 daemon（复用已有内核时用不到；需要拉起时 daemon 会因缺少它而退出）
	ProxyMode   string // 已解析：proxyWails 或 proxyLoopback
	CloseMode   string
	ShowVersion bool
}

// daemonArgs 返回拉起 daemon 时追加的参数（不含 --data-dir，它由 daemonctl 按 DataDir 传入）。
func (c config) daemonArgs() []string {
	if c.PluginsDir == "" {
		return nil
	}
	return []string{"--plugins-dir", c.PluginsDir}
}

// resolveProxyMode 把 --proxy-mode 解析成具体的承载方式：auto 在 Windows 选回环服务，其余平台选 Wails 资源处理器。
// 未知取值是错误，不回退。
func resolveProxyMode(value, goos string) (string, error) {
	switch value {
	case proxyAuto:
		if goos == "windows" {
			return proxyLoopback, nil
		}
		return proxyWails, nil
	case proxyWails, proxyLoopback:
		return value, nil
	}
	return "", fmt.Errorf("--proxy-mode 只能是 auto、wails 或 loopback，得到 %q", value)
}

func resolveCloseMode(value string) (string, error) {
	switch value {
	case closeDestroy, closeHide:
		return value, nil
	}
	return "", fmt.Errorf("--close-mode 只能是 destroy 或 hide，得到 %q", value)
}

// parseConfig 解析命令行。exeDir 是外壳可执行文件所在目录（--daemon-bin 的默认值取它下面的 duohelm）。
// 显式给出的路径参数不得为空串或纯空白：它们不会被当作“未设置”而悄悄回退到默认值。
// 返回 [flag.ErrHelp] 表示用户请求了帮助（用法已写入 out）。
func parseConfig(args []string, goos, exeDir string, out io.Writer) (config, error) {
	fs := flag.NewFlagSet("duohelm-desktop", flag.ContinueOnError)
	fs.SetOutput(out)
	var (
		dataDir    = fs.String("data-dir", "", "数据目录（默认与 duohelm CLI 相同的用户配置目录）")
		daemonBin  = fs.String("daemon-bin", "", "duohelm 可执行文件（默认：本程序同目录下的 duohelm）")
		pluginsDir = fs.String("plugins-dir", "", "插件根目录，拉起 daemon 时传给它的 --plugins-dir")
		proxyMode  = fs.String("proxy-mode", proxyAuto, "页面与 /api/ 的承载方式：auto（Windows 用 loopback，其余用 wails）、wails、loopback")
		closeMode  = fs.String("close-mode", closeDestroy, "关窗驻留托盘的做法：destroy（销毁窗口与 WebView）或 hide")
		showVer    = fs.Bool("version", false, "打印版本并退出")
	)
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("不接受位置参数：%q", fs.Args())
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	cfg := config{ShowVersion: *showVer}
	if cfg.ShowVersion {
		return cfg, nil
	}
	abs := func(name, value string) (string, error) {
		if strings.TrimSpace(value) == "" {
			return "", fmt.Errorf("--%s 不能为空", name)
		}
		p, err := filepath.Abs(value)
		if err != nil {
			return "", fmt.Errorf("--%s %q: %w", name, value, err)
		}
		return p, nil
	}
	var err error
	if set["data-dir"] {
		if cfg.DataDir, err = abs("data-dir", *dataDir); err != nil {
			return config{}, err
		}
	} else if cfg.DataDir, err = apistate.DefaultDataDir(); err != nil {
		return config{}, err
	}
	if set["daemon-bin"] {
		cfg.DaemonBin, err = abs("daemon-bin", *daemonBin)
	} else {
		name := "duohelm"
		if goos == "windows" {
			name += ".exe"
		}
		cfg.DaemonBin, err = abs("daemon-bin", filepath.Join(exeDir, name))
	}
	if err != nil {
		return config{}, err
	}
	if set["plugins-dir"] {
		if cfg.PluginsDir, err = abs("plugins-dir", *pluginsDir); err != nil {
			return config{}, err
		}
	}
	if cfg.ProxyMode, err = resolveProxyMode(*proxyMode, goos); err != nil {
		return config{}, err
	}
	if cfg.CloseMode, err = resolveCloseMode(*closeMode); err != nil {
		return config{}, err
	}
	return cfg, nil
}

package main

import (
	"debug/buildinfo"
	"debug/elf"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// checkStaticELF 检查 path 是 ELF 且是真正的静态链接：没有动态加载器（PT_INTERP）也没有任何 DT_NEEDED 依赖库。
// 返回的 detail 是给人看的证据。不是 ELF（例如 Windows 或 macOS 上的二进制）、读取失败都返回错误——读不出来不等于“静态”。
func checkStaticELF(path string) (string, error) {
	f, err := elf.Open(path)
	if err != nil {
		return "", fmt.Errorf("不是可解析的 ELF: %w", err)
	}
	defer func() { _ = f.Close() }()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return "", errors.New("有 PT_INTERP（需要动态加载器），不是静态链接")
		}
	}
	libs, err := f.ImportedLibraries()
	if err != nil {
		return "", fmt.Errorf("读取 DT_NEEDED 失败: %w", err)
	}
	if len(libs) > 0 {
		return "", fmt.Errorf("依赖共享库 %s，不是静态链接", strings.Join(libs, ", "))
	}
	return fmt.Sprintf("ELF %s %s，无 PT_INTERP，无 DT_NEEDED", f.Class, f.Type), nil
}

// goBuildInfo 读出二进制的 Go 版本与 CGO_ENABLED 构建设置。
func goBuildInfo(path string) (goVersion, cgo string, err error) {
	bi, err := buildinfo.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	for _, s := range bi.Settings {
		if s.Key == "CGO_ENABLED" {
			cgo = s.Value
		}
	}
	return bi.GoVersion, cgo, nil
}

// graphicsPkg 匹配 Debian 系里图形栈的包名：X11 / Wayland / GTK / Qt / WebKit / Cairo / Pango / Mesa / DRM / SDL 的库与服务端。
var graphicsPkg = regexp.MustCompile(`^(x11-|xorg|xserver-|xauth$|xkb-data|libx11|libxcb|libxext|libxrender|libxi6|libxtst|libxkb|libxau|libxdmcp|libwayland|libgtk|libgdk|libwebkit|libgl1|libglx|libegl|libgles|libdrm|libcairo|libpango|libqt|qt[56]|libsdl|mesa-)`)

// graphicsPackages 从 `dpkg-query -W -f '${Package}\n'` 的输出里挑出图形栈相关的包名。
func graphicsPackages(dpkgList string) []string {
	var out []string
	for _, ln := range strings.Split(dpkgList, "\n") {
		if n := strings.TrimSpace(ln); n != "" && graphicsPkg.MatchString(n) {
			out = append(out, n)
		}
	}
	return out
}

// graphicsEnv 返回已设置的图形会话环境变量名（DISPLAY / WAYLAND_DISPLAY）。
func graphicsEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		if (k == "DISPLAY" || k == "WAYLAND_DISPLAY") && v != "" {
			out = append(out, k)
		}
	}
	return out
}

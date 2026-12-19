package main

import (
	"bytes"
	"errors"
	"flag"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode"

	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// TestUniqueIDIsValidDBusName 锁定单实例 ID 的合法性。规则与 Wails v3.1.0 的 singleInstanceNames 一致（Linux 上
// 不合法会让外壳启动失败，而 macOS / Windows 上发现不了）：点分、至少两段，每段非空、不以数字开头、只含 [A-Za-z0-9_-]；
// Wails 追加 ".SingleInstance" 作为总线名，总长不超过 255。
func TestUniqueIDIsValidDBusName(t *testing.T) {
	if uniqueID != "cn.duohelm.desktop" {
		t.Fatalf("uniqueID = %q，必须固定为 cn.duohelm.desktop（改动会让新旧版本互相看不到对方的实例）", uniqueID)
	}
	if err := checkDBusName(uniqueID + ".SingleInstance"); err != nil {
		t.Fatalf("uniqueID 不是合法的 D-Bus 名称: %v", err)
	}
}

func checkDBusName(name string) error {
	if len(name) > 255 {
		return errors.New("超过 255 字节")
	}
	elems := strings.Split(name, ".")
	if len(elems) < 2 {
		return errors.New("至少需要两段")
	}
	for _, e := range elems {
		if e == "" {
			return errors.New("存在空段")
		}
		if unicode.IsDigit(rune(e[0])) {
			return errors.New("段以数字开头: " + e)
		}
		for _, r := range e {
			if r != '_' && r != '-' && (r >= 128 || !unicode.IsLetter(r) && !unicode.IsDigit(r)) {
				return errors.New("段含非法字符: " + e)
			}
		}
	}
	return nil
}

// 锁定检查函数自身：它必须真的拒绝 Wails 会拒绝的名字，否则上面的测试是空壳。
func TestCheckDBusNameRejectsInvalid(t *testing.T) {
	for _, bad := range []string{"", "desktop", "cn..duohelm", "cn.1duohelm", ".cn.duohelm", "cn.duohelm.", "cn.duo helm", "cn.duo:helm", "cn.丁.x"} {
		if checkDBusName(bad) == nil {
			t.Errorf("checkDBusName(%q) 应当拒绝", bad)
		}
	}
	if err := checkDBusName("com.example.app_1-x"); err != nil {
		t.Errorf("合法名称被拒绝: %v", err)
	}
}

func TestResolveProxyMode(t *testing.T) {
	cases := []struct {
		value, goos, want string
		wantErr           bool
	}{
		{"auto", "windows", proxyLoopback, false},
		{"auto", "darwin", proxyWails, false},
		{"auto", "linux", proxyWails, false},
		{"wails", "windows", proxyWails, false}, // 显式选择不受平台影响
		{"loopback", "linux", proxyLoopback, false},
		{"", "linux", "", true}, // 空串不是 auto
		{"AUTO", "linux", "", true},
		{"wails ", "linux", "", true},
		{"http", "windows", "", true},
	}
	for _, c := range cases {
		got, err := resolveProxyMode(c.value, c.goos)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("resolveProxyMode(%q, %q) = %q, %v；want %q, err=%v", c.value, c.goos, got, err, c.want, c.wantErr)
		}
	}
}

func parse(t *testing.T, goos string, args ...string) (config, error) {
	t.Helper()
	var out bytes.Buffer
	return parseConfig(args, goos, filepath.Join(t.TempDir(), "bin"), &out)
}

func TestParseConfigDefaults(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	wantData, err := apistate.DefaultDataDir()
	if err != nil {
		t.Fatal(err)
	}
	exeDir := filepath.Join(t.TempDir(), "bin")
	for goos, name := range map[string]string{"linux": "duohelm", "darwin": "duohelm", "windows": "duohelm.exe"} {
		cfg, err := parseConfig(nil, goos, exeDir, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("%s: %v", goos, err)
		}
		if cfg.DataDir != wantData || cfg.DaemonBin != filepath.Join(exeDir, name) || cfg.PluginsDir != "" {
			t.Errorf("%s: 路径默认值不对: %+v", goos, cfg)
		}
		if cfg.CloseMode != closeDestroy || cfg.ShowVersion {
			t.Errorf("%s: 默认关窗模式应为 destroy 且不是 --version: %+v", goos, cfg)
		}
		if cfg.daemonArgs() != nil {
			t.Errorf("%s: 没有 --plugins-dir 时不应传参: %v", goos, cfg.daemonArgs())
		}
	}
	win, _ := parseConfig(nil, "windows", exeDir, &bytes.Buffer{})
	mac, _ := parseConfig(nil, "darwin", exeDir, &bytes.Buffer{})
	if win.ProxyMode != proxyLoopback || mac.ProxyMode != proxyWails {
		t.Errorf("auto 解析错误: windows=%q darwin=%q", win.ProxyMode, mac.ProxyMode)
	}
}

func TestParseConfigExplicit(t *testing.T) {
	dir := t.TempDir()
	data, bin, plugins := filepath.Join(dir, "data"), filepath.Join(dir, "x", "duohelm-custom"), filepath.Join(dir, "plugins")
	cfg, err := parse(t, "linux", "--data-dir", data, "--daemon-bin="+bin, "--plugins-dir", plugins, "--proxy-mode", "loopback", "--close-mode", "hide",
		"--daemon-arg=--auto-setup-venv", "--daemon-arg", "--wheel-dir=/opt/duo helm/wheels")
	if err != nil {
		t.Fatal(err)
	}
	extra := []string{"--auto-setup-venv", "--wheel-dir=/opt/duo helm/wheels"}
	want := config{DataDir: data, DaemonBin: bin, PluginsDir: plugins, DaemonExtra: extra, ProxyMode: proxyLoopback, CloseMode: closeHide}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("cfg = %+v，want %+v", cfg, want)
	}
	if got := cfg.daemonArgs(); !reflect.DeepEqual(got, append([]string{"--plugins-dir", plugins}, extra...)) {
		t.Errorf("daemonArgs = %v", got)
	}
	// 没有 --plugins-dir 时 --daemon-arg 仍然透传。
	only, err := parse(t, "linux", "--daemon-arg=--offline-venv")
	if err != nil || !reflect.DeepEqual(only.daemonArgs(), []string{"--offline-venv"}) {
		t.Errorf("仅 --daemon-arg: %v %v", only.daemonArgs(), err)
	}
	// 相对路径变成绝对路径：daemon 以不同的工作目录被拉起。
	rel, err := parse(t, "linux", "--data-dir", "rel-data", "--plugins-dir", "rel-plugins")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(rel.DataDir) || !filepath.IsAbs(rel.PluginsDir) {
		t.Errorf("相对路径应转为绝对路径: %+v", rel)
	}
}

func TestParseConfigRejects(t *testing.T) {
	for _, args := range [][]string{
		{"--data-dir", ""},    // 显式空串不是“未设置”
		{"--data-dir", "  "},  // 纯空白
		{"--daemon-bin", ""},  // 同上：不回退到默认二进制
		{"--plugins-dir", ""}, // 同上
		{"--plugins-dir", "\t"},
		{"--daemon-arg", ""}, // 空串是笔误
		{"--daemon-arg", "  "},
		{"--daemon-arg=--data-dir=x"}, // 数据目录只由外壳的 --data-dir 决定
		{"--daemon-arg", "-data-dir"},
		{"--proxy-mode", "x"},
		{"--proxy-mode", ""},
		{"--close-mode", "minimize"},
		{"--close-mode", ""},
		{"extra"},
		{"--no-such-flag"},
	} {
		if cfg, err := parse(t, "linux", args...); err == nil {
			t.Errorf("参数 %q 应被拒绝，得到 %+v", args, cfg)
		}
	}
}

func TestParseConfigVersionAndHelp(t *testing.T) {
	cfg, err := parse(t, "linux", "--version")
	if err != nil || !cfg.ShowVersion {
		t.Fatalf("--version: %+v, %v", cfg, err)
	}
	var out bytes.Buffer
	if _, err := parseConfig([]string{"-h"}, "linux", "x", &out); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("-h 应返回 flag.ErrHelp，得到 %v", err)
	}
	for _, name := range []string{"--data-dir", "--daemon-bin", "--plugins-dir", "--proxy-mode", "--close-mode", "--version"} {
		if !strings.Contains(out.String(), name[1:]) {
			t.Errorf("用法里缺少 %s:\n%s", name, out.String())
		}
	}
}

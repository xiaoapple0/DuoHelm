package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// releaseDir 在临时目录里造一个外壳所在目录；dirs 建成目录，files 建成普通文件。目录名带空格与中文。
func releaseDir(t *testing.T, dirs, files []string) string {
	t.Helper()
	exeDir := filepath.Join(t.TempDir(), "Duo Helm 绿色版")
	if err := os.Mkdir(exeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if err := os.Mkdir(filepath.Join(exeDir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(exeDir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return exeDir
}

func parseIn(t *testing.T, exeDir string, args ...string) (config, error) {
	t.Helper()
	args = append([]string{"--data-dir", filepath.Join(t.TempDir(), "data")}, args...)
	return parseConfig(args, "windows", exeDir, &bytes.Buffer{})
}

func TestParseConfigDiscoversReleaseLayout(t *testing.T) {
	exeDir := releaseDir(t, []string{"plugins", "wheels", "python"}, nil)
	cfg, err := parseIn(t, exeDir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--plugins-dir", filepath.Join(exeDir, "plugins"),
		"--auto-setup-venv", "--offline-venv",
		"--wheel-dir=" + filepath.Join(exeDir, "wheels"),
		"--python-dir=" + filepath.Join(exeDir, "python"),
	}
	if got := cfg.daemonArgs(); !reflect.DeepEqual(got, want) {
		t.Errorf("daemonArgs = %q，want %q", got, want)
	}
}

// 只有 plugins/（开发布局）：不追加环境准备参数。没有 plugins/：什么都不发现。
func TestParseConfigDiscoveryPartialLayouts(t *testing.T) {
	exeDir := releaseDir(t, []string{"plugins"}, nil)
	cfg, err := parseIn(t, exeDir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"--plugins-dir", filepath.Join(exeDir, "plugins")}; !reflect.DeepEqual(cfg.daemonArgs(), want) {
		t.Errorf("只有 plugins: daemonArgs = %q，want %q", cfg.daemonArgs(), want)
	}
	cfg, err = parseIn(t, releaseDir(t, []string{"wheels", "python"}, nil))
	if err != nil || cfg.daemonArgs() != nil {
		t.Errorf("没有 plugins: daemonArgs = %q, err = %v", cfg.daemonArgs(), err)
	}
}

// 不完整的发行包与同名的非目录项一律报错，不退回联网准备环境，也不当作“没有”。
func TestParseConfigDiscoveryRejectsBrokenLayouts(t *testing.T) {
	for name, c := range map[string]struct {
		dirs, files []string
		mention     string
	}{
		"缺 python":      {[]string{"plugins", "wheels"}, nil, "python"},
		"缺 wheels":      {[]string{"plugins", "python"}, nil, "wheels"},
		"plugins 是文件":   {nil, []string{"plugins"}, "plugins"},
		"wheels 是文件":    {[]string{"plugins", "python"}, []string{"wheels"}, "wheels"},
		"python 是文件":    {[]string{"plugins", "wheels"}, []string{"python"}, "python"},
		"wheels 是文件且单独": {[]string{"plugins"}, []string{"wheels"}, "wheels"},
	} {
		cfg, err := parseIn(t, releaseDir(t, c.dirs, c.files))
		if err == nil {
			t.Errorf("%s: 应报错，得到 %q", name, cfg.daemonArgs())
		} else if !strings.Contains(err.Error(), c.mention) {
			t.Errorf("%s: 错误应提到 %s: %v", name, c.mention, err)
		}
	}
}

// 显式给了 --plugins-dir 或 --daemon-arg 就完全不发现（即使同级目录不完整），空串仍然报错。
func TestParseConfigExplicitArgsDisableDiscovery(t *testing.T) {
	full := releaseDir(t, []string{"plugins", "wheels", "python"}, nil)
	broken := releaseDir(t, []string{"plugins", "wheels"}, nil)
	other := t.TempDir()
	for _, exeDir := range []string{full, broken} {
		cfg, err := parseIn(t, exeDir, "--plugins-dir", other)
		if want := []string{"--plugins-dir", other}; err != nil || !reflect.DeepEqual(cfg.daemonArgs(), want) {
			t.Errorf("显式 --plugins-dir: %q, %v", cfg.daemonArgs(), err)
		}
		cfg, err = parseIn(t, exeDir, "--daemon-arg=--api=true")
		if want := []string{"--api=true"}; err != nil || !reflect.DeepEqual(cfg.daemonArgs(), want) {
			t.Errorf("显式 --daemon-arg: %q, %v", cfg.daemonArgs(), err)
		}
		for _, args := range [][]string{{"--plugins-dir", ""}, {"--daemon-arg", ""}} {
			if _, err := parseIn(t, exeDir, args...); err == nil {
				t.Errorf("%q 应被拒绝", args)
			}
		}
	}
}

// 悬空链接不是“不存在”。
func TestParseConfigDiscoveryRejectsDanglingLink(t *testing.T) {
	exeDir := releaseDir(t, nil, nil)
	if err := os.Symlink(filepath.Join(exeDir, "gone"), filepath.Join(exeDir, "plugins")); err != nil {
		t.Skipf("本机不能创建符号链接（Windows 需要开发者模式或管理员权限）: %v", err)
	}
	if cfg, err := parseIn(t, exeDir); err == nil {
		t.Errorf("悬空链接应报错，得到 %q", cfg.daemonArgs())
	}
}

// lstat / stat 的其他错误是“未知”，不当作“没有”。
func TestDiscoverLayoutStatErrors(t *testing.T) {
	exeDir := releaseDir(t, []string{"plugins", "wheels", "python"}, nil)
	for _, name := range []string{"plugins", "wheels", "python"} {
		failing := func(next statFunc) statFunc {
			return func(p string) (fs.FileInfo, error) {
				if filepath.Base(p) == name {
					return nil, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrPermission}
				}
				return next(p)
			}
		}
		for label, fns := range map[string][2]statFunc{"lstat": {failing(os.Lstat), os.Stat}, "stat": {os.Lstat, failing(os.Stat)}} {
			plugins, args, err := discoverLayout(exeDir, fns[0], fns[1])
			if !errors.Is(err, fs.ErrPermission) {
				t.Errorf("%s %s: plugins=%q args=%q err=%v，应返回权限错误", label, name, plugins, args, err)
			}
		}
	}
}

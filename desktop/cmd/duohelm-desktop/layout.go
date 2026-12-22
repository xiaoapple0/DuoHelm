package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// 发行布局里与外壳同级的三个目录：Windows NSIS 安装目录就是这个形状（packaging/lib/stage.mjs）。
const (
	layoutPlugins = "plugins"
	layoutWheels  = "wheels"
	layoutPython  = "python"
)

type statFunc func(string) (fs.FileInfo, error)

// discoverLayout 在没有显式参数时，按外壳所在目录补出拉起 daemon 需要的参数：
//   - 没有 plugins/：什么都不补；
//   - 只有 plugins/（开发布局）：只给 pluginsDir；
//   - 另有 wheels/ 与 python/：同时开启离线环境准备；二者只有其一视为发行包不完整，报错。
//
// --auto-setup-venv 永远与 --offline-venv 一起给出：缺文件时不得悄悄联网。
func discoverLayout(exeDir string, lstat, stat statFunc) (pluginsDir string, daemonArgs []string, err error) {
	// 只有“不存在”算没有。先 lstat 是为了让悬空链接报错，而不是在 stat 里表现成“不存在”。
	probe := func(name string) (string, bool, error) {
		p := filepath.Join(exeDir, name)
		if _, err := lstat(p); errors.Is(err, fs.ErrNotExist) {
			return p, false, nil
		} else if err != nil {
			return p, false, fmt.Errorf("检查 %s: %w", p, err)
		}
		fi, err := stat(p)
		if err != nil {
			return p, false, fmt.Errorf("检查 %s: %w", p, err)
		}
		if !fi.IsDir() {
			return p, false, fmt.Errorf("%s 不是目录", p)
		}
		return p, true, nil
	}
	plugins, ok, err := probe(layoutPlugins)
	if err != nil || !ok {
		return "", nil, err
	}
	wheels, hasWheels, err := probe(layoutWheels)
	if err != nil {
		return "", nil, err
	}
	python, hasPython, err := probe(layoutPython)
	if err != nil {
		return "", nil, err
	}
	switch {
	case !hasWheels && !hasPython:
		return plugins, nil, nil
	case !hasWheels:
		return "", nil, fmt.Errorf("发行包不完整：有 %s 但缺少 %s", python, wheels)
	case !hasPython:
		return "", nil, fmt.Errorf("发行包不完整：有 %s 但缺少 %s", wheels, python)
	}
	return plugins, []string{"--auto-setup-venv", "--offline-venv", "--wheel-dir=" + wheels, "--python-dir=" + python}, nil
}

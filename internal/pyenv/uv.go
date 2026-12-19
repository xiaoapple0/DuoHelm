package pyenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"time"
)

// versionTimeout 是 uv --version 的时限。
const versionTimeout = 10 * time.Second

var versionRe = regexp.MustCompile(`^uv (\d+\.\d+\.\d+[0-9A-Za-z.+-]*)`)

// UV 是定位并验证过的 uv 可执行文件。
type UV struct {
	Path    string // 绝对路径
	Version string // uv --version 解析出的版本号，如 0.13.9
}

// ResolveUV 按优先级定位 uv：显式路径 → exeDir 下随附的 uv（Windows 为 uv.exe）→ 仅当 lookPATH 为真时的 PATH 查找。
// 某一级给出了候选（显式路径非空，或随附文件存在）却不可用时直接返回错误，不会静默回退到下一级；
// 只有“这一级没有候选”才继续。候选必须是可执行的普通文件，且 uv --version 能解析出版本，否则 Fail-Closed。
func ResolveUV(explicitPath, exeDir string, lookPATH bool) (UV, error) {
	if explicitPath != "" {
		return checkUV(explicitPath)
	}
	if exeDir != "" {
		name := "uv"
		if runtime.GOOS == "windows" {
			name = "uv.exe"
		}
		cand := filepath.Join(exeDir, name)
		if _, err := os.Lstat(cand); err == nil {
			return checkUV(cand)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return UV{}, fmt.Errorf("pyenv: 检查随附 uv %s: %w", cand, err)
		}
	}
	if lookPATH {
		p, err := exec.LookPath("uv")
		if err != nil {
			return UV{}, fmt.Errorf("pyenv: 在 PATH 中找不到 uv: %w", err)
		}
		return checkUV(p)
	}
	return UV{}, errors.New("pyenv: 找不到 uv：未指定路径，可执行文件同目录也没有随附的 uv")
}

func checkUV(path string) (UV, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return UV{}, fmt.Errorf("pyenv: 解析 uv 路径 %q: %w", path, err)
	}
	fi, err := os.Stat(abs) // 跟随符号链接：包管理器常把 uv 装成链接
	if err != nil {
		return UV{}, fmt.Errorf("pyenv: uv %s 不可用: %w", abs, err)
	}
	if !fi.Mode().IsRegular() {
		return UV{}, fmt.Errorf("pyenv: uv %s 不是普通文件（%v）", abs, fi.Mode().Type())
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
		return UV{}, fmt.Errorf("pyenv: uv %s 没有可执行权限", abs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), versionTimeout)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, abs, "--version")
	cmd.Stdout = &out
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return UV{}, fmt.Errorf("pyenv: 运行 %s --version 失败: %w", abs, err)
	}
	m := versionRe.FindSubmatch(bytes.TrimSpace(out.Bytes()))
	if m == nil {
		return UV{}, fmt.Errorf("pyenv: 无法从 %s --version 的输出解析版本: %q", abs, bytes.TrimSpace(out.Bytes()))
	}
	return UV{Path: abs, Version: string(m[1])}, nil
}

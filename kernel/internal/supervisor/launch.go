package supervisor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// venvPython 返回插件 .venv 内的解释器路径：Windows 是 .venv\Scripts\python.exe，其他系统是 .venv/bin/python。
// 在 Windows 上它通常是转发器（launcher stub），会再派生真实的 Python 解释器子进程，
// 所以内核记录的直接子进程 pid 与插件 os.getpid() 上报的可能不同；两层都在 proctree 的 Job 里统一回收。
func venvPython(pluginDir, goos string) string {
	if goos == "windows" {
		return filepath.Join(pluginDir, ".venv", "Scripts", "python.exe")
	}
	return filepath.Join(pluginDir, ".venv", "bin", "python")
}

// DefaultCommandBuilder 以 cmd.Dir = pluginDir 直接拉起插件 .venv 内的解释器：python -m <entrypoint>。
// 依赖安装（uv sync --frozen --directory <pluginDir>）是独立的环境准备步骤，不在这里执行、也不计入握手时限；
// 不经 uv run 包装，避免多一层进程。解释器不存在是永久错误（插件会直转 failed，不重试）。
func DefaultCommandBuilder(spec LaunchSpec) (*exec.Cmd, error) {
	if spec.Manifest == nil {
		return nil, permanent(errors.New("supervisor: 清单为空"))
	}
	py, err := filepath.Abs(venvPython(spec.PluginDir, runtime.GOOS))
	if err != nil {
		return nil, permanent(fmt.Errorf("supervisor: 解析解释器路径: %w", err))
	}
	if strings.TrimSpace(spec.Manifest.Plugin.Entrypoint) == "" {
		return nil, permanent(errors.New("supervisor: 清单 entrypoint 为空"))
	}
	info, err := os.Stat(py) // 跟随符号链接：POSIX 上 .venv/bin/python 通常是指向系统解释器的链接
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, permanent(fmt.Errorf("supervisor: 插件 .venv 解释器不存在（%s）：请先在插件目录执行 uv sync --frozen 准备环境", py))
	case err != nil:
		return nil, permanent(fmt.Errorf("supervisor: 检查解释器 %s: %w", py, err))
	case !info.Mode().IsRegular():
		return nil, permanent(fmt.Errorf("supervisor: 解释器路径 %s 不是普通文件（%v）", py, info.Mode().Type()))
	}
	cmd := exec.Command(py, "-m", spec.Manifest.Plugin.Entrypoint)
	cmd.Dir = spec.PluginDir
	// 解释器的 stdout 经管道时默认块缓冲，日志会迟迟不出现；强制无缓冲与 UTF-8，便于逐行转发。
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1", "PYTHONUTF8=1")
	return cmd, nil
}

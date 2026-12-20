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

	"github.com/xiaoapple0/duohelm/internal/pluginipc"
)

// venvPython 返回插件默认环境 <pluginDir>/.venv 内的解释器路径。
func venvPython(pluginDir, goos string) string {
	return venvInterpreter(filepath.Join(pluginDir, ".venv"), goos)
}

// venvInterpreter 返回环境目录内的解释器路径：Windows 是 <venvDir>\Scripts\python.exe，其他系统是 <venvDir>/bin/python。
// 在 Windows 上它通常是转发器（launcher stub），会再派生真实的 Python 解释器子进程，
// 所以内核记录的直接子进程 pid 与插件里 os.getpid() 上报的可能不同；两层都在 proctree 的 Job 里统一回收。
func venvInterpreter(venvDir, goos string) string {
	if goos == "windows" {
		return filepath.Join(venvDir, "Scripts", "python.exe")
	}
	return filepath.Join(venvDir, "bin", "python")
}

// DefaultCommandBuilder 以 cmd.Dir = pluginDir 直接拉起环境目录内的解释器：python -m <entrypoint>。
// 环境目录取 spec.VenvDir，空则为 <pluginDir>/.venv。
// 依赖安装（uv sync --frozen）是独立的环境准备步骤，不在这里执行、也不计入握手时限；
// 不经 uv run 包装，避免多一层进程。解释器不存在是永久错误（插件会直转 failed，不重试）。
func DefaultCommandBuilder(spec LaunchSpec) (*exec.Cmd, error) {
	if spec.Manifest == nil {
		return nil, permanent(errors.New("supervisor: 清单为空"))
	}
	explicit := spec.VenvDir != ""
	venvDir := spec.VenvDir
	if !explicit {
		venvDir = filepath.Join(spec.PluginDir, ".venv")
	}
	py, err := filepath.Abs(venvInterpreter(venvDir, runtime.GOOS))
	if err != nil {
		return nil, permanent(fmt.Errorf("supervisor: 解析解释器路径: %w", err))
	}
	if strings.TrimSpace(spec.Manifest.Plugin.Entrypoint) == "" {
		return nil, permanent(errors.New("supervisor: 清单 entrypoint 为空"))
	}
	info, err := os.Stat(py) // 跟随符号链接：POSIX 上 .venv/bin/python 通常是指向系统解释器的链接
	switch {
	case errors.Is(err, fs.ErrNotExist) && explicit:
		return nil, permanent(fmt.Errorf("supervisor: 插件环境 %s 的解释器不存在（%s）：请先执行 duohelm plugin setup，或让 daemon 带 --auto-setup-venv 启动", venvDir, py))
	case errors.Is(err, fs.ErrNotExist):
		return nil, permanent(fmt.Errorf("supervisor: 插件 .venv 解释器不存在（%s）：请先在插件目录执行 uv sync --frozen 准备环境", py))
	case err != nil:
		return nil, permanent(fmt.Errorf("supervisor: 检查解释器 %s: %w", py, err))
	case !info.Mode().IsRegular():
		return nil, permanent(fmt.Errorf("supervisor: 解释器路径 %s 不是普通文件（%v）", py, info.Mode().Type()))
	}
	cmd := exec.Command(py, "-m", spec.Manifest.Plugin.Entrypoint)
	cmd.Dir = spec.PluginDir
	// 强制无缓冲与 UTF-8（stdout 经管道时默认块缓冲，日志会迟迟不出现），并禁写字节码缓存（安装目录只读、.app 签名封印不被破坏）；
	// 与网关 host 共用 pluginipc.InterpreterEnv，不各写一遍。
	cmd.Env = pluginipc.InterpreterEnv(os.Environ())
	return cmd, nil
}

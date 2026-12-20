package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/xiaoapple0/duohelm/internal/pluginipc"
)

// ErrVenvMissing 表示插件目录里没有可用的 .venv 解释器：宿主不创建环境，必须先在插件目录执行 uv sync --frozen。
var ErrVenvMissing = errors.New("host: 插件 .venv 解释器不存在")

// LaunchSpec 是 [Config.CommandBuilder] 的入参。
type LaunchSpec struct {
	// PluginDir 是插件目录的绝对路径。
	PluginDir string
	Manifest  *Manifest
}

// venvPython 返回插件 .venv 内的解释器路径：Windows 是 .venv\Scripts\python.exe，其他系统是 .venv/bin/python。
// 在 Windows 上它通常是转发器（launcher stub），会再派生真实的 Python 解释器子进程，所以直接子进程的 pid 与插件
// os.getpid() 上报的可能不同；两层都在 proctree 的同一个 Job 里统一回收。
func venvPython(pluginDir, goos string) string {
	if goos == "windows" {
		return filepath.Join(pluginDir, ".venv", "Scripts", "python.exe")
	}
	return filepath.Join(pluginDir, ".venv", "bin", "python")
}

// defaultCommandBuilder 以 cmd.Dir = PluginDir 直接拉起插件 .venv 内的解释器：python -m <entrypoint>。
// 不经 uv run 包装，避免多一层进程，也不联网、不安装依赖。解释器不存在返回包装了 [ErrVenvMissing] 的错误，附准备命令。
func defaultCommandBuilder(spec LaunchSpec) (*exec.Cmd, error) {
	py := venvPython(spec.PluginDir, runtime.GOOS)
	info, err := os.Stat(py) // 跟随符号链接：POSIX 上 .venv/bin/python 通常是指向系统解释器的链接
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("%w（%s）：请先在插件目录执行 uv sync --frozen --directory %s 准备环境", ErrVenvMissing, py, spec.PluginDir)
	case err != nil:
		return nil, fmt.Errorf("host: 检查解释器 %s: %w", py, err)
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("host: 解释器路径 %s 不是普通文件（%v）", py, info.Mode().Type())
	}
	cmd := exec.Command(py, "-m", spec.Manifest.Entrypoint)
	cmd.Dir = spec.PluginDir
	// 强制无缓冲与 UTF-8（stdout 经管道时默认块缓冲，日志会迟迟不出现），并禁写字节码缓存（安装目录只读、.app 签名封印不被破坏）；
	// 与内核 supervisor 共用 pluginipc.InterpreterEnv，不各写一遍。
	cmd.Env = pluginipc.InterpreterEnv(os.Environ())
	return cmd, nil
}

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/xiaoapple0/duohelm/internal/pyenv"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// venvSetup 是 daemon 的“拉起前自动准备插件环境”（Issue #87 P8.1b，--auto-setup-venv）。
//
// 它不在 daemon 启动阶段同步建环境（uv sync 可能耗时数分钟，会推迟控制 API 就绪），而是包装每个插件的
// supervisor.CommandBuilder：每次拉起尝试在构造命令之前调用 [pyenv.EnsureEnv]，成功后把环境目录交给默认构造器。
// 这样：
//   - 停用（plugins.disabled）的插件不会走到构造器，不建环境；
//   - 耗时的 uv sync 在该插件自己的运行协程里进行，不计入握手时限，可被 Stop / Pause 经 spec.Ctx 取消；
//   - 失败（找不到 uv、锁文件缺失、uv 非零退出……）作为永久错误让该插件进入 failed 并带明确原因，不重试，
//     其他插件互不影响；人修好后再 start 会重新准备；
//   - 已就绪的环境由 pyenv 的完成标记幂等跳过，崩溃退避重启不会反复同步。
type venvSetup struct {
	dataDir   string
	uvBin     string // --uv-bin；空则按“随附 → PATH”定位
	exeDir    string // 可执行文件所在目录（随附 uv 的位置）；空表示不查随附
	wheelDir  string // 已解析为绝对路径的本地 wheel 目录，空表示不用
	pythonDir string // 已解析为绝对路径的随包内置受管 Python 目录；空表示沿用 pyenv 默认（数据目录下的 python，可联网下载）
	offline   bool
	logger    *slog.Logger

	mu sync.Mutex
	uv string // 定位成功后缓存：失败不缓存，下次拉起重新定位
}

// executableDir 返回当前可执行文件所在目录；取不到时返回空串（视为没有随附 uv，不退化到别处）。
func executableDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Dir(exe)
}

// resolveUV 定位 uv 并缓存成功结果。
func (v *venvSetup) resolveUV() (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.uv != "" {
		return v.uv, nil
	}
	uv, err := pyenv.ResolveUV(v.uvBin, v.exeDir, true)
	if err != nil {
		return "", err
	}
	v.uv = uv.Path
	return v.uv, nil
}

// wrap 返回先准备环境、再委托 base 构造命令的构造器。base 看到的 spec.VenvDir 是 pyenv 准备好的环境目录。
func (v *venvSetup) wrap(base supervisor.CommandBuilder) supervisor.CommandBuilder {
	if base == nil {
		base = supervisor.DefaultCommandBuilder
	}
	return func(spec supervisor.LaunchSpec) (*exec.Cmd, error) {
		uv, err := v.resolveUV()
		if err != nil {
			return nil, fmt.Errorf("自动准备插件环境: 定位 uv 失败: %w", err)
		}
		ctx := spec.Ctx
		if ctx == nil {
			ctx = context.Background()
		}
		res, err := pyenv.EnsureEnv(ctx, pyenv.Options{
			PluginDir: spec.PluginDir, DataDir: v.dataDir, UVBin: uv, Offline: v.offline, WheelDir: v.wheelDir,
			PythonDir: v.pythonDir, ManagedPythonOnly: v.pythonDir != "",
		})
		if err != nil {
			return nil, fmt.Errorf("自动准备插件环境失败: %w", err)
		}
		if res.Synced {
			v.logger.Info("已准备插件环境", "plugin_dir", filepath.Base(spec.PluginDir), "plugin_id", res.PluginID, "env_dir", res.EnvDir, "offline", v.offline)
		}
		spec.VenvDir = res.EnvDir
		return base(spec)
	}
}

// validateVenvFlags 校验自动建环境相关参数的组合：uv / wheel 目录 / 离线只在 --auto-setup-venv 时有意义，
// 单独给出会被静默忽略，是用法错误；显式给出的空白路径是笔误而不是“用默认值”。
func validateVenvFlags(auto bool, uvBin, wheelDir, pythonDir string, uvSet, wheelSet, pythonSet, offline bool) error {
	if !auto {
		switch {
		case uvSet || uvBin != "":
			return usagef("--uv-bin 只在 --auto-setup-venv 时使用\n%s", daemonUsage)
		case wheelSet || wheelDir != "":
			return usagef("--wheel-dir 只在 --auto-setup-venv 时使用\n%s", daemonUsage)
		case pythonSet || pythonDir != "":
			return usagef("--python-dir 只在 --auto-setup-venv 时使用\n%s", daemonUsage)
		case offline:
			return usagef("--offline-venv 只在 --auto-setup-venv 时使用\n%s", daemonUsage)
		}
		return nil
	}
	if (uvSet || uvBin != "") && strings.TrimSpace(uvBin) == "" {
		return usagef("--uv-bin 不能为空白\n%s", daemonUsage)
	}
	if (wheelSet || wheelDir != "") && strings.TrimSpace(wheelDir) == "" {
		return usagef("--wheel-dir 不能为空白\n%s", daemonUsage)
	}
	if (pythonSet || pythonDir != "") && strings.TrimSpace(pythonDir) == "" {
		return usagef("--python-dir 不能为空白\n%s", daemonUsage)
	}
	return nil
}

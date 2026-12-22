package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/xiaoapple0/duohelm/internal/pyenv"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// 插件的清单文件名：与内核的插件发现同一口径（只用来判断“这个子目录是不是插件”，清单内容由 pyenv 校验）。
const pluginManifestName = pyenv.ManifestName

// setupFlags 是 plugin setup 的命令行参数。
type setupFlags struct {
	all        bool
	pluginsDir string
	uvBin      string
	wheelDir   string
	pythonDir  string
	offline    bool
}

// setupEntry 是一个插件的环境准备结果（--json 的数组元素）。
type setupEntry struct {
	Name     string `json:"name"`      // 插件目录名（与 plugin list 的 NAME 同一口径）
	PluginID string `json:"plugin_id"` // 清单里的插件 ID；准备失败且读不出时为空
	OK       bool   `json:"ok"`
	Synced   bool   `json:"synced"`            // 本次是否真的调用了 uv sync；环境已就绪被幂等跳过时为 false
	EnvDir   string `json:"env_dir,omitempty"` // 环境目录
	Python   string `json:"python,omitempty"`  // 环境内解释器
	Error    string `json:"error,omitempty"`
}

// setupReport 是 --json 的顶层文档。
type setupReport struct {
	OK      bool         `json:"ok"`
	DataDir string       `json:"data_dir"`
	UV      string       `json:"uv"`
	Offline bool         `json:"offline"`
	Plugins []setupEntry `json:"plugins"`
}

func newPluginSetupCmd(g *globals, env *Env) *cobra.Command {
	var f setupFlags
	cmd := &cobra.Command{
		Use:   "setup [<插件目录名>|--all]",
		Short: "为插件准备独立的 Python 环境（uv sync --frozen，环境放数据目录，不连接内核、不写审计）",
		Long: "按插件目录的 pyproject.toml 与 uv.lock 在数据目录 <数据目录>/venvs/<plugin_id>-<uv.lock 哈希前 12 位> 里准备插件独立的 .venv，\n" +
			"插件目录本身（可以是只读安装目录）不写入任何文件；已就绪的环境幂等跳过，指向的 Python 已不存在时重建；\n" +
			"该环境属于另一份程序的内置 Python 时不改动它，改用末尾加 --python-dir 哈希的目录。环境目录口径与 duohelm daemon --auto-setup-venv 完全一致，\n" +
			"所以安装器可以先执行本命令建好环境，再启动 daemon。直接调用 uv，不经 daemon、不写审计。\n" +
			"某个插件失败不影响其余插件，全部处理完后只要有失败就以退出码 1 退出；--json 时先输出完整结果再退出（与 audit verify 同一例外）。",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPluginSetup(g, env, cmd, args, f)
		},
	}
	cmd.Flags().BoolVar(&f.all, "all", false, "为插件目录下的全部插件准备环境（与 <插件目录名> 二选一）")
	cmd.Flags().StringVar(&f.pluginsDir, "plugins-dir", "", "插件根目录（必填，与 daemon 的 --plugins-dir 相同）")
	cmd.Flags().StringVar(&f.uvBin, "uv-bin", "", "uv 可执行文件路径（默认先找 duohelm 同目录随附的 uv，再查 PATH）")
	cmd.Flags().StringVar(&f.wheelDir, "wheel-dir", "", "本地 wheel 目录，经 uv --find-links 使用，必须是已存在的目录")
	cmd.Flags().StringVar(&f.pythonDir, "python-dir", "", "随包内置的受管 Python 目录，必须是已存在的目录；给出后 uv 只使用其中的 Python，不用系统 Python、不下载")
	cmd.Flags().BoolVar(&f.offline, "offline", false, "离线模式：uv 以 --offline --no-index 运行，不访问网络")
	return cmd
}

// checkSetupArgs 校验参数组合并返回要处理的目录名选择：name 非空是单个插件，否则是 --all。
func checkSetupArgs(cmd *cobra.Command, args []string, f setupFlags) (name string, err error) {
	switch {
	case f.all && len(args) == 1:
		return "", Usagef("<插件目录名> 与 --all 不能同时使用")
	case !f.all && len(args) == 0:
		return "", Usagef("必须给出 <插件目录名> 或 --all")
	}
	if strings.TrimSpace(f.pluginsDir) == "" { // 省略与显式给空白都是用法错误：没有默认的插件根目录
		return "", Usagef("必须用 --plugins-dir 指定非空白的插件根目录")
	}
	if cmd.Flags().Changed("uv-bin") && strings.TrimSpace(f.uvBin) == "" {
		return "", Usagef("--uv-bin 不能为空白")
	}
	if cmd.Flags().Changed("wheel-dir") && strings.TrimSpace(f.wheelDir) == "" {
		return "", Usagef("--wheel-dir 不能为空白")
	}
	if cmd.Flags().Changed("python-dir") && strings.TrimSpace(f.pythonDir) == "" {
		return "", Usagef("--python-dir 不能为空白")
	}
	if f.all {
		return "", nil
	}
	name = args[0]
	if err := checkPluginDirName(name); err != nil {
		return "", err
	}
	return name, nil
}

// checkPluginDirName 要求 name 是插件根目录下的一级目录名：不含路径分隔符、不是 "." 或 ".."、不以 "." 开头
// （daemon 的发现同样跳过以 "." 开头的子目录）。这既防止借 <插件目录名> 逃出插件根目录，也保证与 daemon 口径一致。
func checkPluginDirName(name string) error {
	if strings.TrimSpace(name) == "" {
		return Usagef("插件目录名不能为空白")
	}
	if strings.ContainsAny(name, `/\`) || filepath.Base(name) != name || strings.HasPrefix(name, ".") || strings.ContainsRune(name, 0) {
		return Usagef("插件目录名 %q 不合法：只能是插件根目录下的一级目录名，不得含路径分隔符或以 . 开头", name)
	}
	return nil
}

func runPluginSetup(g *globals, env *Env, cmd *cobra.Command, args []string, f setupFlags) error {
	name, err := checkSetupArgs(cmd, args, f)
	if err != nil {
		return err
	}
	if err := g.checkDataDir(cmd); err != nil {
		return err
	}
	pluginsDir, err := absDir("plugins-dir", f.pluginsDir)
	if err != nil {
		return err
	}
	wheelDir := ""
	if f.wheelDir != "" {
		if wheelDir, err = absDir("wheel-dir", f.wheelDir); err != nil {
			return err
		}
	}
	pythonDir := ""
	if f.pythonDir != "" {
		if pythonDir, err = absDir("python-dir", f.pythonDir); err != nil {
			return err
		}
	}
	dataDir, err := setupDataDir(g.dataDir)
	if err != nil {
		return err
	}
	names, err := setupTargets(pluginsDir, name)
	if err != nil {
		return err
	}
	uv, err := pyenv.ResolveUV(f.uvBin, env.ExeDir, true)
	if err != nil {
		return fmt.Errorf("定位 uv: %w", err)
	}

	report := setupReport{OK: true, DataDir: dataDir, UV: uv.Path, Offline: f.offline, Plugins: make([]setupEntry, 0, len(names))}
	for _, n := range names {
		ent := setupEntry{Name: n}
		res, err := pyenv.EnsureEnv(cmd.Context(), pyenv.Options{
			PluginDir: filepath.Join(pluginsDir, n), DataDir: dataDir, UVBin: uv.Path, Offline: f.offline, WheelDir: wheelDir,
			PythonDir: pythonDir, ManagedPythonOnly: pythonDir != "",
		})
		ent.PluginID = res.PluginID
		if err != nil {
			if cmd.Context().Err() != nil { // 被取消（Ctrl+C）：不再继续处理后面的插件
				return fmt.Errorf("准备插件 %s 的环境: %w", cell(n), err)
			}
			ent.Error = err.Error()
			report.OK = false
		} else {
			ent.OK, ent.Synced, ent.EnvDir, ent.Python = true, res.Synced, res.EnvDir, res.Python
		}
		report.Plugins = append(report.Plugins, ent)
	}

	if g.json {
		err = writeSetupJSON(env.Stdout, report)
	} else {
		err = writeSetupHuman(env.Stdout, report)
	}
	if err != nil {
		return err
	}
	if !report.OK {
		return fmt.Errorf("%d 个插件的环境准备失败", countSetupFailures(report))
	}
	return nil
}

func countSetupFailures(r setupReport) int {
	n := 0
	for _, e := range r.Plugins {
		if !e.OK {
			n++
		}
	}
	return n
}

// absDir 把目录参数转成绝对路径并确认它是目录。
func absDir(flagName, dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("--%s %q: %w", flagName, dir, err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("--%s %q: %w", flagName, dir, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("--%s %q 不是目录", flagName, dir)
	}
	return abs, nil
}

// setupDataDir 返回数据目录的绝对路径：与 daemon 同一口径，显式给出的取绝对路径，省略时用 [apistate.DefaultDataDir]。
func setupDataDir(dir string) (string, error) {
	if dir == "" {
		def, err := apistate.DefaultDataDir()
		if err != nil {
			return "", fmt.Errorf("确定默认数据目录: %w", err)
		}
		dir = def
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("--data-dir %q: %w", dir, err)
	}
	return abs, nil
}

// setupTargets 返回要处理的插件目录名（升序）。name 非空时只处理该目录，它必须是含 duohelm.toml 的目录；
// 否则按 daemon 的发现规则枚举：只看直接子目录（符号链接按目标判断）、跳过以 "." 开头的、没有 duohelm.toml 的子目录不是插件。
func setupTargets(pluginsDir, name string) ([]string, error) {
	if name != "" {
		ok, err := isPluginDir(pluginsDir, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("插件根目录 %s 下没有插件 %q（需要是含 %s 的子目录）", pluginsDir, name, pluginManifestName)
		}
		return []string{name}, nil
	}
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		return nil, fmt.Errorf("读取插件目录: %w", err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		ok, err := isPluginDir(pluginsDir, e.Name())
		if err != nil {
			return nil, err
		}
		if ok {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// isPluginDir 判断 pluginsDir/name 是否是插件目录：是目录（跟随符号链接），且 duohelm.toml 存在（Lstat：悬空链接也算存在，
// 交给 pyenv 判为不合法，而不是当作“没有清单”静默跳过）。状态读取失败是错误，不当作“不是”。
func isPluginDir(pluginsDir, name string) (bool, error) {
	dir := filepath.Join(pluginsDir, name)
	fi, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("读取插件目录项 %q: %w", name, err)
	}
	if !fi.IsDir() {
		return false, nil
	}
	if _, err := os.Lstat(filepath.Join(dir, pluginManifestName)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("读取插件 %q 的清单状态: %w", name, err)
	}
	return true, nil
}

func writeSetupJSON(w io.Writer, r setupReport) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

var setupTableHeader = []string{"NAME", "PLUGIN ID", "RESULT", "ENV DIR / ERROR"}

func writeSetupHuman(w io.Writer, r setupReport) error {
	if len(r.Plugins) == 0 {
		_, err := io.WriteString(w, "没有插件\n")
		return err
	}
	rows := make([][]string, 0, len(r.Plugins))
	for _, e := range r.Plugins {
		switch {
		case !e.OK:
			rows = append(rows, []string{cell(e.Name), cell(e.PluginID), "failed", cell(e.Error)})
		case e.Synced:
			rows = append(rows, []string{cell(e.Name), cell(e.PluginID), "synced", cell(e.EnvDir)})
		default:
			rows = append(rows, []string{cell(e.Name), cell(e.PluginID), "ready", cell(e.EnvDir)})
		}
	}
	return writeTable(w, setupTableHeader, rows)
}

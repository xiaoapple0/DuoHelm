// Package pyenv 为 Python 插件在数据目录里准备独立的 .venv（Issue #87 P8.1a）：定位 uv、严格校验插件目录里的
// 三个文件、按 uv.lock 的 SHA-256 判定幂等并调用 uv sync --frozen --no-dev 建环境。
// 纯 Go、无 CGO，只依赖标准库与 go-toml，不依赖 kernel、gateway（archtest R3），也不依赖 internal/proctree（R8），
// 所以 CLI、daemon 与网关宿主都可以直接复用。
//
// # 环境目录与插件目录分离
//
// 插件目录（打包后位于只读安装目录）不写入任何文件；环境放在
// <数据目录>/venvs/<plugin_id>-<uv.lock SHA-256 前 12 位十六进制>，经 UV_PROJECT_ENVIRONMENT 交给 uv。
// uv.lock 变化即得到新的目录名，旧目录不会被复用或自动清理（清理旧环境属后续里程碑）。
// 上述目录里的环境属于另一份程序的内置 Python、或无法判断时，不碰它，改用末尾多一段
// “-<PythonDir 路径 SHA-256 前 8 位>”的专用目录（见下节）。
//
// # 完成标记
//
// 环境目录内的标记文件 [MarkerName] 记录已同步的完整 uv.lock SHA-256，在 uv 成功退出、解释器存在且 uv.lock 在同步期间
// 未变化之后才以“临时文件 + fsync + 重命名”原子写入。判定“环境已就绪”必须同时满足：标记是普通文件且内容与当前 uv.lock
// 哈希一致、解释器是普通文件、环境指向的 Python 仍可用（见下节）。任何读取或解析异常都当作“未就绪”并重新同步
// （unknown 不等于 ready）。
// 同步失败（非零退出、超时、取消、校验失败）一律删除整个环境目录，不留下半成品。
//
// # 环境指向的 Python（Issue #167）
//
// 环境的 pyvenv.cfg 用 home 记着基础 Python 的绝对路径；程序目录移动或内置 Python 换版本后它会失效，而 Windows 上环境内的
// python.exe 是独立的转发程序，仍然存在。所以就绪判定与同步后的校验都核对 home：
//   - home 里有解释器，且 ManagedPythonOnly 时位于 PythonDir 内：可用；没有 ManagedPythonOnly 时 uv 可能用系统 Python，不要求位置。
//   - home 已不存在或没有解释器：在原目录重建。
//   - home 有效但不在 PythonDir 内（两份程序共用数据目录），或 pyvenv.cfg 异常：旧环境可能正被插件使用，原样保留，
//     在专用目录里新建；之后两份程序各用各的，互不重建。
//
// # 隔离
//
// 传给 uv 的环境先剔除继承来的 UV_* 、PIP_*、PYTHON* 与 VIRTUAL_ENV（宿主机的 uv 配置、索引与解释器选择不得影响结果），
// 再显式设置 UV_PROJECT_ENVIRONMENT、UV_PYTHON_INSTALL_DIR、UV_CACHE_DIR（默认都在数据目录下，绝不写宿主机全局目录），
// 并设置 UV_NO_CONFIG=1，使 uv 不读取宿主机用户级与系统级的 uv.toml。
//
// # 已知边界
//
//   - 同一进程内对同一环境目录的并发 EnsureEnv 由互斥锁串行化；跨进程（daemon 与 CLI 同时准备同一插件）没有文件锁，
//     依赖 uv 自身对环境与缓存的加锁，本包不额外保证。
//   - 超时或取消时只强杀 uv 进程本身，不做进程树回收（R8 把 proctree 收口在 supervisor）；uv 为构建 sdist 临时派生的 Python
//     子进程可能短暂残留；若它们仍占用环境目录里的文件（Windows 上会阻止删除），失败清理的 RemoveAll 可能不完整，
//     这时没有完成标记，下次 EnsureEnv 一律重新同步，不会把半成品当作就绪。
//   - PythonDir 里同时有多个版本（例如把新版压缩包覆盖解压到旧目录）时，只要 home 仍有效就继续使用旧版本。
//   - home 已不存在而插件仍在运行（程序目录在运行中被移走）时，原地重建会影响该进程；Windows 上被占用的文件删不掉，
//     同步会失败，停止插件后重试即可。
//   - 离线组合 --frozen + --offline + --no-index + --find-links 能否按锁文件哈希装上本地 wheel 由探针 P8（probes/p8-packaging-update，
//     P8.4a）在 Windows、Linux 与 macOS 三平台实测：发布包（锁文件来源是相对路径 ../../wheels）装上，wheel 被改 1 字节被哈希拒绝；
//     本包只固定参数拼装，并有“已有本地 uv 缓存”时的真实 uv 测试。
package pyenv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
)

const (
	// ManifestName、PyprojectName、LockName 是插件目录里必须存在的三个文件。
	ManifestName  = "duohelm.toml"
	PyprojectName = "pyproject.toml"
	LockName      = "uv.lock"

	// MarkerName 是环境目录内记录已同步 uv.lock SHA-256 的标记文件名。
	MarkerName = ".duohelm-lock.sha256"

	// HashPrefixLen 是环境目录名里 uv.lock 哈希的十六进制长度。
	HashPrefixLen = 12

	// DefaultTimeout 是 uv sync 的默认总时限（含首次联网下载与构建）。
	DefaultTimeout = 10 * time.Minute

	maxManifestSize  = 1 << 20
	maxPyprojectSize = 4 << 20
	maxLockSize      = 64 << 20
	maxIDLen         = 128
	outputTail       = 4096
	killGrace        = 2 * time.Second
)

var (
	// ErrInvalidPlugin 表示插件目录不满足环境准备的前置条件（缺文件、符号链接、非法内容）。
	ErrInvalidPlugin = errors.New("pyenv: 插件目录不合法")
	// ErrSync 表示 uv sync 没有成功（非零退出、超时、启动失败或同步后校验失败）。
	ErrSync = errors.New("pyenv: 同步插件环境失败")

	// 与 kernel/internal/manifest.ValidatePluginID 同一口径：反向域名，小写字母数字，至少两段（根 internal 受 R3
	// 约束不能导入 manifest，所以在此复述）。它同时保证 ID 不含路径分隔符、不含大小写差异，
	// 因此在大小写不敏感的文件系统上不同 ID 不会映射到同一个环境目录。maxIDLen 是本包额外的路径长度上限。
	idRe = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9-]+)+$`)

	utf8BOM = []byte("\xef\xbb\xbf")

	envLocks sync.Map // 环境目录 → *sync.Mutex
)

// Options 是 [EnsureEnv] 的入参。
type Options struct {
	PluginDir string // 插件目录（可只读）；必填
	DataDir   string // 数据目录，环境放在其 venvs 子目录；必填
	UVBin     string // uv 可执行文件路径（通常来自 [ResolveUV]）；必填
	Offline   bool   // 追加 --offline --no-index，并设 UV_PYTHON_DOWNLOADS=never
	// WheelDir 非空时追加 --find-links <WheelDir>（离线与在线都生效）；必须是已存在的目录。
	WheelDir  string
	PythonDir string // UV_PYTHON_INSTALL_DIR，默认 <DataDir>/python
	// ManagedPythonOnly 为 true 时，PythonDir 是随包内置的运行时（python-build-standalone，Issue #87 门禁 PY_RUNTIME）：
	// 额外设 UV_PYTHON_PREFERENCE=only-managed 与 UV_PYTHON_DOWNLOADS=never——只用 PythonDir 里的受管 Python，
	// 不使用宿主机上的系统 Python，也绝不联网下载。要求 PythonDir 显式给出且是已存在的目录（否则返回参数错误、不启动 uv）。
	ManagedPythonOnly bool
	CacheDir          string        // UV_CACHE_DIR，默认 <DataDir>/uv-cache
	Timeout           time.Duration // uv sync 总时限，<= 0 取 [DefaultTimeout]
}

// Result 是 [EnsureEnv] 的结果。
type Result struct {
	PluginID   string
	EnvDir     string // 即交给 supervisor 的 VenvDir
	Python     string // 环境内解释器的绝对路径
	LockSHA256 string // uv.lock 的完整 SHA-256（小写十六进制）
	Synced     bool   // 本次是否真的调用了 uv sync（幂等跳过时为 false）
}

// EnvDirName 返回环境目录名 <plugin_id>-<lockSHA256 前 12 位>。
func EnvDirName(pluginID, lockSHA256 string) string {
	return pluginID + "-" + lockSHA256[:min(len(lockSHA256), HashPrefixLen)]
}

// PythonPath 返回环境目录内的解释器路径：Windows 是 Scripts\python.exe，其他系统是 bin/python。
func PythonPath(envDir string) string {
	return pythonPath(envDir, runtime.GOOS)
}

func pythonPath(envDir, goos string) string {
	if goos == "windows" {
		return filepath.Join(envDir, "Scripts", "python.exe")
	}
	return filepath.Join(envDir, "bin", "python")
}

// EnsureEnv 确保插件的环境已按当前 uv.lock 同步好：已就绪则直接返回（Synced=false），否则调用 uv sync。
// 任何前置校验失败返回满足 errors.Is(err, ErrInvalidPlugin) 的错误且不会启动 uv；同步失败返回满足
// errors.Is(err, ErrSync) 的错误（或 ctx 的取消错误），并已删除环境目录。
func EnsureEnv(ctx context.Context, opts Options) (Result, error) {
	if ctx == nil {
		return Result{}, errors.New("pyenv: ctx 不能为 nil")
	}
	o, err := normalize(opts)
	if err != nil {
		return Result{}, err
	}
	pl, err := loadPlugin(o.PluginDir)
	if err != nil {
		return Result{}, err
	}
	res := Result{PluginID: pl.id, LockSHA256: pl.lockSHA}
	venvs := filepath.Join(o.DataDir, "venvs")
	// 锁以常规目录为键：选择目录与同步都在锁内，专用目录也由同一把锁覆盖。
	mu, _ := envLocks.LoadOrStore(filepath.Join(venvs, EnvDirName(pl.id, pl.lockSHA)), new(sync.Mutex))
	lock := mu.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()

	target := pickEnv(venvs, pl, o)
	res.EnvDir = target.dir
	res.Python = PythonPath(res.EnvDir)
	if target.ready {
		return res, nil
	}
	if err := ensureDir(venvs); err != nil {
		return Result{}, fmt.Errorf("%w: 准备环境根目录: %w", ErrSync, err)
	}
	for _, d := range []string{o.PythonDir, o.CacheDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return Result{}, fmt.Errorf("%w: 创建目录 %s: %w", ErrSync, d, err)
		}
	}
	if target.reset {
		if err := os.RemoveAll(res.EnvDir); err != nil {
			return Result{}, fmt.Errorf("%w: 删除损坏的环境 %s（若有插件正在使用，请先停止）: %w", ErrSync, res.EnvDir, err)
		}
	}
	// 先删标记：同步中途崩溃或失败后，旧标记不能让半成品被当作就绪。标记位置可能被破坏成（非空）目录，
	// 所以用 RemoveAll，否则 markerReady 判为未就绪后这里会永久无法自愈。
	if err := os.RemoveAll(filepath.Join(res.EnvDir, MarkerName)); err != nil {
		return Result{}, fmt.Errorf("%w: 删除旧标记: %w", ErrSync, err)
	}

	if err := runSync(ctx, o, res.EnvDir); err != nil {
		_ = os.RemoveAll(res.EnvDir)
		if target.gone && errors.Is(err, ErrSync) {
			err = fmt.Errorf("%w（旧环境 %s 的 Python 已不存在，正在原地重建；若仍有插件在使用它，请先停止再重试）", err, res.EnvDir)
		}
		return Result{}, err
	}
	if err := verifySynced(o, res); err != nil {
		_ = os.RemoveAll(res.EnvDir)
		return Result{}, err
	}
	if err := writeMarker(res.EnvDir, pl.lockSHA); err != nil {
		_ = os.RemoveAll(res.EnvDir)
		return Result{}, fmt.Errorf("%w: 写入完成标记: %w", ErrSync, err)
	}
	res.Synced = true
	return res, nil
}

func normalize(opts Options) (Options, error) {
	o := opts
	abs := func(name, p string) (string, error) {
		if strings.TrimSpace(p) == "" {
			return "", fmt.Errorf("pyenv: %s 不能为空", name)
		}
		a, err := filepath.Abs(p)
		if err != nil {
			return "", fmt.Errorf("pyenv: 解析 %s: %w", name, err)
		}
		return a, nil
	}
	var err error
	if o.PluginDir, err = abs("PluginDir", o.PluginDir); err != nil {
		return o, err
	}
	if o.DataDir, err = abs("DataDir", o.DataDir); err != nil {
		return o, err
	}
	if o.UVBin, err = abs("UVBin", o.UVBin); err != nil {
		return o, err
	}
	if o.ManagedPythonOnly && o.PythonDir == "" {
		return o, errors.New("pyenv: ManagedPythonOnly 必须同时给出 PythonDir")
	}
	if o.PythonDir == "" {
		o.PythonDir = filepath.Join(o.DataDir, "python")
	}
	if o.CacheDir == "" {
		o.CacheDir = filepath.Join(o.DataDir, "uv-cache")
	}
	if o.PythonDir, err = abs("PythonDir", o.PythonDir); err != nil {
		return o, err
	}
	if o.CacheDir, err = abs("CacheDir", o.CacheDir); err != nil {
		return o, err
	}
	if o.ManagedPythonOnly {
		fi, err := os.Stat(o.PythonDir)
		if err != nil {
			return o, fmt.Errorf("pyenv: 内置 Python 目录 PythonDir 不可用: %w", err)
		}
		if !fi.IsDir() {
			return o, fmt.Errorf("pyenv: PythonDir %s 不是目录", o.PythonDir)
		}
	}
	if o.WheelDir != "" {
		if o.WheelDir, err = abs("WheelDir", o.WheelDir); err != nil {
			return o, err
		}
		fi, err := os.Stat(o.WheelDir)
		if err != nil {
			return o, fmt.Errorf("pyenv: WheelDir 不可用: %w", err)
		}
		if !fi.IsDir() {
			return o, fmt.Errorf("pyenv: WheelDir %s 不是目录", o.WheelDir)
		}
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	return o, nil
}

// ensureDir 创建 dir（0700）并确认它是真正的目录而不是符号链接。
func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s 不是普通目录（%v）", dir, fi.Mode().Type())
	}
	return nil
}

// syncArgs 拼装 uv 参数。--directory 指向插件目录；离线追加 --offline --no-index；WheelDir 非空追加 --find-links。
func syncArgs(o Options) []string {
	args := []string{"sync", "--frozen", "--no-dev", "--directory", o.PluginDir}
	if o.Offline {
		args = append(args, "--offline", "--no-index")
	}
	if o.WheelDir != "" {
		args = append(args, "--find-links", o.WheelDir)
	}
	return args
}

// syncEnv 构造 uv 的环境：剔除继承来的 UV_* 等会改变结果的变量，再设置隔离目录。
func syncEnv(base []string, o Options, envDir string) []string {
	out := make([]string, 0, len(base)+8)
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if name == "" { // Windows 的 "=C:=C:\dir" 之类内部变量原样保留
			out = append(out, kv)
			continue
		}
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "UV_") || strings.HasPrefix(upper, "PIP_") || strings.HasPrefix(upper, "PYTHON") ||
			upper == "VIRTUAL_ENV" || upper == "NO_COLOR" {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"UV_PROJECT_ENVIRONMENT="+envDir,
		"UV_PYTHON_INSTALL_DIR="+o.PythonDir,
		"UV_CACHE_DIR="+o.CacheDir,
		"UV_NO_PROGRESS=1",
		"UV_NO_CONFIG=1", // 不读宿主机用户级与系统级 uv.toml（镜像源、Python 下载、缓存配置）
		"NO_COLOR=1",
	)
	if o.Offline || o.ManagedPythonOnly {
		out = append(out, "UV_PYTHON_DOWNLOADS=never")
	}
	if o.ManagedPythonOnly {
		out = append(out, "UV_PYTHON_PREFERENCE=only-managed")
	}
	return out
}

func runSync(ctx context.Context, o Options, envDir string) error {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	var tail tailBuffer
	cmd := exec.CommandContext(ctx, o.UVBin, syncArgs(o)...)
	cmd.Dir = o.PluginDir
	cmd.Env = syncEnv(os.Environ(), o, envDir)
	cmd.Stdout = &tail
	cmd.Stderr = &tail
	// ctx 结束时 CommandContext 强杀 uv；若 uv 的子孙进程仍握着输出管道，WaitDelay 保证 Wait 在宽限期后照样返回。
	cmd.WaitDelay = killGrace
	werr := cmd.Run()
	if ctx.Err() != nil {
		return syncCtxErr(ctx, o.Timeout)
	}
	if werr != nil {
		if cmd.ProcessState == nil { // 进程根本没起来（路径不存在、无执行权限等）
			return fmt.Errorf("%w: 启动 uv: %w", ErrSync, werr)
		}
		return fmt.Errorf("%w: uv sync 失败（%v）：%s", ErrSync, werr, tail.String())
	}
	return nil
}

func syncCtxErr(ctx context.Context, timeout time.Duration) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: uv sync 超过 %v 仍未完成", ErrSync, timeout)
	}
	return fmt.Errorf("pyenv: 同步被取消: %w", ctx.Err())
}

// verifySynced 在 uv 成功退出后确认解释器存在、环境指向可用的 Python（与就绪判定同一口径，否则下次又判未就绪、反复重建），
// 且 uv.lock 在同步期间没有变化。
func verifySynced(o Options, res Result) error {
	if !isRegular(res.Python) {
		return fmt.Errorf("%w: uv 成功退出但解释器 %s 不存在或不是普通文件", ErrSync, res.Python)
	}
	if st, err := inspectPython(res.EnvDir, o); st != pythonCurrent {
		return fmt.Errorf("%w: uv 成功退出但环境的 Python 不可用: %w", ErrSync, err)
	}
	pl, err := loadPlugin(o.PluginDir)
	if err != nil {
		return fmt.Errorf("%w: 同步后重新校验插件目录: %w", ErrSync, err)
	}
	if pl.lockSHA != res.LockSHA256 {
		return fmt.Errorf("%w: uv.lock 在同步期间发生变化", ErrSync)
	}
	return nil
}

// isRegular 跟随符号链接判断 path 是否指向普通文件（POSIX 上 bin/python 通常是指向解释器的链接）。
func isRegular(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// markerReady 判断环境是否已按 lockSHA 同步完成：标记是普通文件且内容一致，解释器存在。任何异常都是“未就绪”。
// 它不核对环境指向的 Python，完整的就绪判定见 pickEnv。
func markerReady(envDir, lockSHA string) bool {
	marker := filepath.Join(envDir, MarkerName)
	fi, err := os.Lstat(marker)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 256 {
		return false
	}
	b, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(b)) != lockSHA {
		return false
	}
	return isRegular(pythonPath(envDir, runtime.GOOS))
}

// writeMarker 以“同目录临时文件 + fsync + 重命名”原子写入标记。
func writeMarker(envDir, lockSHA string) (err error) {
	f, err := os.CreateTemp(envDir, ".duohelm-lock-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if _, err = f.WriteString(lockSHA + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(envDir, MarkerName))
}

type plugin struct {
	id      string
	lockSHA string
}

// loadPlugin 校验插件目录的三个文件并返回插件 id 与 uv.lock 哈希。读取、解析或校验失败一律是错误。
// 三个文件都经同一个 os.Root 打开（与 kernel/internal/manifest.Load 同口径）：dir 本身可以经符号链接访问，
// 但目录内的文件路径无法借符号链接逃出插件目录。
func loadPlugin(dir string) (plugin, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return plugin{}, fmt.Errorf("%w: 打开插件目录 %s: %w", ErrInvalidPlugin, dir, err)
	}
	defer func() { _ = root.Close() }()
	manifestBytes, err := readPluginFile(root, dir, ManifestName, maxManifestSize)
	if err != nil {
		return plugin{}, err
	}
	pyBytes, err := readPluginFile(root, dir, PyprojectName, maxPyprojectSize)
	if err != nil {
		return plugin{}, err
	}
	lockBytes, err := readPluginFile(root, dir, LockName, maxLockSize)
	if err != nil {
		return plugin{}, err
	}
	var m struct {
		Plugin struct {
			ID string `toml:"id"`
		} `toml:"plugin"`
	}
	// UTF-8 BOM 常由 Windows 编辑器写入，manifest.Parse 会剥掉它；这里同口径处理，否则同一份清单两边判定不一致。
	if err := toml.Unmarshal(bytes.TrimPrefix(manifestBytes, utf8BOM), &m); err != nil {
		return plugin{}, fmt.Errorf("%w: 解析 %s: %w", ErrInvalidPlugin, ManifestName, err)
	}
	if len(m.Plugin.ID) > maxIDLen || !idRe.MatchString(m.Plugin.ID) {
		return plugin{}, fmt.Errorf("%w: %s 的 plugin.id %q 不是合法插件 ID（%s，最长 %d）", ErrInvalidPlugin, ManifestName, m.Plugin.ID, idRe, maxIDLen)
	}
	var py map[string]any
	if err := toml.Unmarshal(bytes.TrimPrefix(pyBytes, utf8BOM), &py); err != nil {
		return plugin{}, fmt.Errorf("%w: 解析 %s: %w", ErrInvalidPlugin, PyprojectName, err)
	}
	sum := sha256.Sum256(lockBytes)
	return plugin{id: m.Plugin.ID, lockSHA: hex.EncodeToString(sum[:])}, nil
}

// readPluginFile 经 root 读取插件目录下的普通文件 name：不跟随符号链接（含 Windows 的符号链接与联接点）、非空、
// 不超过 limit，并确认打开的句柄就是 Lstat 看到的那个文件（防 Lstat 与 Open 之间被换成链接）。dir 只用于报错文案。
func readPluginFile(root *os.Root, dir, name string, limit int64) ([]byte, error) {
	path := filepath.Join(dir, name)
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s %s", ErrInvalidPlugin, path, fmt.Sprintf(format, args...))
	}
	li, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, bad("不存在")
	case err != nil:
		return nil, bad("无法检查: %v", err)
	case !li.Mode().IsRegular():
		return nil, bad("不是普通文件（%v；符号链接一律拒绝）", li.Mode().Type())
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, bad("无法打开: %v", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, bad("无法检查: %v", err)
	}
	if !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		return nil, bad("在检查与打开之间发生变化")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, bad("读取失败: %v", err)
	}
	if int64(len(b)) > limit {
		return nil, bad("超过 %d 字节上限", limit)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, bad("内容为空")
	}
	return b, nil
}

// tailBuffer 只保留写入内容的最后 outputTail 字节，用于在 uv 失败时给出有界的错误说明。
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > outputTail {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-outputTail:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(string(t.buf), "?"))
}

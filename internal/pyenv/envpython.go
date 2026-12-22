package pyenv

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"
)

const (
	pyvenvCfgName    = "pyvenv.cfg"
	maxPyvenvCfgSize = 64 << 10
	pythonDirHashLen = 8
)

var majorMinorRe = regexp.MustCompile(`^[0-9]+\.[0-9]+`)

// envPython 是环境与其基础 Python（pyvenv.cfg 的 home）的关系。零值是 pythonUnknown：判断不了就不当作可用。
type envPython int

const (
	pythonUnknown envPython = iota // 环境目录或 pyvenv.cfg 异常，或无法确认 home 的状态
	pythonNoEnv                    // 环境目录不存在
	pythonCurrent                  // home 有效；ManagedPythonOnly 时还位于 PythonDir 内
	pythonGone                     // home 已不存在，或其中没有解释器
	pythonForeign                  // home 有效，但不在 PythonDir 内（只在 ManagedPythonOnly 时出现）：属于另一份程序
)

// envTarget 是本次要使用或要准备的环境目录。
type envTarget struct {
	dir   string
	ready bool // 可以直接使用
	// reset 为 true 时，同步前要先删掉 dir：真实 uv 会拒绝没有 pyvenv.cfg 的目录，也会原样接受 home 重复的配置，靠它自己恢复不了。
	reset bool
	// gone 为 true 表示 dir 里是旧环境，且它的基础 Python 已不存在，将原地重建。
	gone bool
}

// pickEnv 选择环境目录。常规目录是 <venvs>/<EnvDirName>；它属于另一份内置 Python、或无法判断时，可能正被别的进程使用，
// 一律不碰，改用带 PythonDir 标识的专用目录（只服务于当前 PythonDir，损坏时可以直接重建）。
func pickEnv(venvs string, pl plugin, o Options) envTarget {
	main := filepath.Join(venvs, EnvDirName(pl.id, pl.lockSHA))
	own := main + "-" + pythonDirHash(o)
	st, _ := inspectPython(main, o)
	if st == pythonCurrent && markerReady(main, pl.lockSHA) {
		return envTarget{dir: main, ready: true}
	}
	ownSt, _ := inspectPython(own, o)
	if ownSt == pythonCurrent && markerReady(own, pl.lockSHA) {
		return envTarget{dir: own, ready: true}
	}
	switch st {
	case pythonNoEnv, pythonCurrent, pythonGone:
		return envTarget{dir: main, gone: st == pythonGone}
	default:
		return envTarget{dir: own, reset: ownSt == pythonUnknown || ownSt == pythonForeign, gone: ownSt == pythonGone}
	}
}

// pythonDirHash 是 PythonDir 的短标识。只有 ManagedPythonOnly 时该目录保证已存在，才解析符号链接；否则目录可能稍后才创建，
// 解析结果前后会不一致。同一目录的不同写法若得到不同标识，只会多建一个环境，不影响正确性。
func pythonDirHash(o Options) string {
	p := o.PythonDir
	if o.ManagedPythonOnly {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
	}
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	sum := sha256.Sum256([]byte(p))
	return hex.EncodeToString(sum[:])[:pythonDirHashLen]
}

// inspectPython 判断 envDir 指向的基础 Python 的状态；结果不是 pythonCurrent 时 error 说明原因。
func inspectPython(envDir string, o Options) (envPython, error) {
	fi, err := os.Lstat(envDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return pythonNoEnv, fmt.Errorf("环境目录 %s 不存在", envDir)
	case err != nil:
		return pythonUnknown, err
	case !fi.IsDir():
		return pythonUnknown, fmt.Errorf("%s 不是普通目录（%v）", envDir, fi.Mode().Type())
	}
	home, version, err := readPyvenvCfg(envDir)
	if err != nil {
		return pythonUnknown, err
	}
	found, err := hasInterpreter(home, version)
	if err != nil {
		return pythonUnknown, fmt.Errorf("检查 Python 目录 %s: %w", home, err)
	}
	if !found {
		return pythonGone, fmt.Errorf("环境指向的 Python 目录 %s 不存在或没有解释器", home)
	}
	if !o.ManagedPythonOnly { // uv 可能用了系统 Python，不要求位置
		return pythonCurrent, nil
	}
	in, err := isInside(home, o.PythonDir)
	if err != nil {
		return pythonUnknown, fmt.Errorf("比较 Python 目录 %s 与 %s: %w", home, o.PythonDir, err)
	}
	if !in {
		return pythonForeign, fmt.Errorf("环境指向的 Python %s 不在内置 Python 目录 %s 内", home, o.PythonDir)
	}
	return pythonCurrent, nil
}

// readPyvenvCfg 读取 pyvenv.cfg 的 home（基础解释器所在目录：Windows 是安装根目录，POSIX 是其 bin）与版本号。
// 与 CPython 的 site.py 同口径：按首个 = 分隔、去掉两侧空白、键名不区分大小写；但 home 重复、为空或不是绝对路径都是错误。
func readPyvenvCfg(envDir string) (home, version string, err error) {
	path := filepath.Join(envDir, pyvenvCfgName)
	fi, err := os.Lstat(path)
	if err != nil {
		return "", "", err
	}
	if !fi.Mode().IsRegular() {
		return "", "", fmt.Errorf("%s 不是普通文件（%v）", path, fi.Mode().Type())
	}
	if fi.Size() > maxPyvenvCfgSize {
		return "", "", fmt.Errorf("%s 超过 %d 字节上限", path, maxPyvenvCfgSize)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	if !utf8.Valid(b) {
		return "", "", fmt.Errorf("%s 不是合法的 UTF-8", path)
	}
	seen := false
	for line := range strings.Lines(string(b)) {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "home":
			if seen {
				return "", "", fmt.Errorf("%s 有多个 home", path)
			}
			seen, home = true, value
		case "version", "version_info":
			version = value
		}
	}
	if !filepath.IsAbs(home) {
		return "", "", fmt.Errorf("%s 的 home %q 缺失或不是绝对路径", path, home)
	}
	return home, version, nil
}

// hasInterpreter 判断 home 里是否有解释器。只有明确的“不存在”算没有，其他错误原样返回。
func hasInterpreter(home, version string) (bool, error) {
	names := []string{"python.exe"}
	if runtime.GOOS != "windows" {
		names = []string{"python3", "python"}
		if v := majorMinorRe.FindString(version); v != "" { // 系统目录里可能只有 python3.12
			names = append(names, "python"+v)
		}
	}
	for _, n := range names {
		fi, err := os.Stat(filepath.Join(home, n))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, err
		}
		if fi.Mode().IsRegular() {
			return true, nil
		}
	}
	return false, nil
}

// isInside 判断 path 解析符号链接后是否严格位于 root 之内。逐级上溯并按文件身份比较，
// 所以不受大小写、短路径名、\\?\ 前缀与 root 自身写法的影响，也不会把 python-old 当成在 python 之内。
func isInside(path, root string) (bool, error) {
	rootInfo, err := os.Stat(root)
	if err != nil {
		return false, err
	}
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, err
	}
	for {
		parent := filepath.Dir(p)
		if parent == p {
			return false, nil
		}
		p = parent
		fi, err := os.Stat(p)
		if err != nil {
			return false, err
		}
		if os.SameFile(fi, rootInfo) {
			return true, nil
		}
	}
}
